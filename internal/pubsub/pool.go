package pubsub

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Guliveer/twitch-miner-go/internal/auth"
	"github.com/Guliveer/twitch-miner-go/internal/constants"
	"github.com/Guliveer/twitch-miner-go/internal/logger"
	"github.com/Guliveer/twitch-miner-go/internal/model"
	"github.com/Guliveer/twitch-miner-go/internal/utils"
)

// MessageHandler processes decoded PubSub messages routed from the pool.
type MessageHandler interface {
	HandlePubSubMessage(ctx context.Context, msg *model.Message)
}

// Pool manages multiple PubSub WebSocket connections, distributing topics
// across them and routing incoming messages to a handler.
type Pool struct {
	mu sync.Mutex

	conns   []*Connection
	auth    auth.Provider
	log     *logger.Logger
	handler MessageHandler

	merged chan *model.Message

	maxTopics int
	maxConns  int

	// dial opens a new connection to the PubSub server. Swappable in tests.
	dial func(ctx context.Context, index int) (*Connection, error)

	// runGroup and runCtx are set while Run is active, so connections created
	// by a later Subscribe are started like the ones that existed before Run.
	runGroup *errgroup.Group
	runCtx   context.Context
}

// errPoolFull reports that a topic did not fit into the pool because every
// connection is full and no further connection may be opened.
var errPoolFull = errors.New("PubSub topic limit reached")

// NewPool creates a new PubSub connection pool.
func NewPool(authProvider auth.Provider, log *logger.Logger, handler MessageHandler) *Pool {
	return &Pool{
		conns:     make([]*Connection, 0, constants.MaxPubSubConns),
		auth:      authProvider,
		log:       log,
		handler:   handler,
		merged:    make(chan *model.Message, 64),
		maxTopics: constants.MaxTopicsPerConn,
		maxConns:  constants.MaxPubSubConns,
		dial: func(ctx context.Context, index int) (*Connection, error) {
			return NewConnection(ctx, index, authProvider, log)
		},
	}
}

// Subscribe distributes topics across connections, creating new connections
// as needed. Each connection holds up to MaxTopicsPerConn topics, and topics
// that are already subscribed on any connection are skipped.
//
// It returns the topics that could not be subscribed, so callers can retry
// them later. When the connection limit is reached, the affected channels and
// topic types are logged; other failures are logged with their cause.
func (p *Pool) Subscribe(ctx context.Context, topics []*model.PubSubTopic) []*model.PubSubTopic {
	p.mu.Lock()
	defer p.mu.Unlock()

	var failed, overflow, errored []*model.PubSubTopic
	var firstErr error
	for _, topic := range topics {
		if !topic.IsUserTopic() && topic.Streamer != nil && topic.Streamer.ChannelID == "" {
			p.log.Warn("Skipping subscription for topic with empty channel_id",
				"topic", topic.TopicType.String(),
				"streamer", topic.Streamer.Username,
			)
			continue
		}

		err := p.subscribeSingle(ctx, topic)
		switch {
		case err == nil:
			continue
		case errors.Is(err, errPoolFull):
			overflow = append(overflow, topic)
		default:
			errored = append(errored, topic)
			if firstErr == nil {
				firstErr = err
			}
		}
		failed = append(failed, topic)
	}

	if len(overflow) > 0 {
		p.log.Warn("PubSub topic limit reached, some topics were not subscribed",
			"dropped", len(overflow),
			"subscribed", p.topicCountLocked(),
			"max_capacity", p.maxConns*p.maxTopics,
			"channels", describeTopics(overflow),
		)
	}
	if len(errored) > 0 {
		p.log.Warn("Failed to subscribe PubSub topics",
			"failed", len(errored),
			"channels", describeTopics(errored),
			"error", firstErr,
		)
	}
	return failed
}

// describeTopics lists the given topics grouped by channel, e.g.
// "alice (raid, predictions-channel-v1), bob (raid)". User topics are grouped
// under "user".
func describeTopics(topics []*model.PubSubTopic) string {
	var owners []string
	types := make(map[string][]string)
	for _, topic := range topics {
		owner := "user"
		if !topic.IsUserTopic() {
			owner = topic.Streamer.Username
			if owner == "" {
				owner = topic.Streamer.ChannelID
			}
		}
		if _, seen := types[owner]; !seen {
			owners = append(owners, owner)
		}
		types[owner] = append(types[owner], topic.TopicType.String())
	}

	parts := make([]string, 0, len(owners))
	for _, owner := range owners {
		parts = append(parts, fmt.Sprintf("%s (%s)", owner, strings.Join(types[owner], ", ")))
	}
	return strings.Join(parts, ", ")
}

// Unsubscribe removes topics from their respective connections. It returns
// the topics that could not be unsubscribed and still occupy a connection, so
// callers can retry them later. Topics held by no connection count as removed.
func (p *Pool) Unsubscribe(topics []*model.PubSubTopic) []*model.PubSubTopic {
	p.mu.Lock()
	defer p.mu.Unlock()

	var failed []*model.PubSubTopic
	for _, topic := range topics {
		found := false
		topicStr := topic.String()

		for _, conn := range p.conns {
			for _, connTopic := range conn.Topics() {
				if connTopic.String() == topicStr {
					if err := conn.Unsubscribe([]*model.PubSubTopic{topic}); err != nil {
						p.log.Error("Failed to unsubscribe topic",
							"topic", topicStr, "error", err)
						failed = append(failed, topic)
					}
					found = true
					break
				}
			}
			if found {
				break
			}
		}

		if !found {
			p.log.Warn("Topic not found in any connection", "topic", topicStr)
		}
	}
	return failed
}

// UnsubscribeStreamer removes all topics associated with a specific streamer.
// It collects topics under lock, then calls Unsubscribe (which handles its own locking).
func (p *Pool) UnsubscribeStreamer(streamer *model.Streamer) error {
	p.mu.Lock()
	var topicsToRemove []*model.PubSubTopic
	for _, conn := range p.conns {
		for _, topic := range conn.Topics() {
			if !topic.IsUserTopic() && topic.Streamer != nil &&
				topic.Streamer.ChannelID == streamer.ChannelID {
				topicsToRemove = append(topicsToRemove, topic)
			}
		}
	}
	p.mu.Unlock()

	if len(topicsToRemove) == 0 {
		p.log.Warn("No topics found", "streamer", streamer.Username)
		return nil
	}

	p.log.Debug("Unsubscribing from streamer topics",
		"streamer", streamer.Username, "count", len(topicsToRemove))

	if failed := p.Unsubscribe(topicsToRemove); len(failed) > 0 {
		return fmt.Errorf("%d topics could not be unsubscribed: %s", len(failed), describeTopics(failed))
	}
	return nil
}

// Run starts all connections and routes messages to the handler.
// It blocks until the context is cancelled or a fatal error occurs.
// Dead connections are automatically reconnected with exponential backoff.
func (p *Pool) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return p.routeMessages(ctx)
	})

	g.Go(func() error {
		return p.healthMonitor(ctx)
	})

	p.mu.Lock()
	p.runGroup, p.runCtx = g, ctx
	for _, conn := range p.conns {
		p.startConnectionLocked(conn)
	}
	p.mu.Unlock()

	err := g.Wait()

	p.mu.Lock()
	p.runGroup, p.runCtx = nil, nil
	p.mu.Unlock()

	return err
}

// startConnectionLocked starts the forwarder and the run loop of a connection
// within the active Run. Must be called with p.mu held while Run is active.
func (p *Pool) startConnectionLocked(conn *Connection) {
	ctx := p.runCtx
	p.startForwarder(ctx, conn)
	p.runGroup.Go(func() error {
		return p.runConnection(ctx, conn)
	})
}

// Close gracefully closes all connections in the pool.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, conn := range p.conns {
		conn.Close()
	}
	p.log.Info("PubSub pool closed", "connections", len(p.conns))
}

// ConnectionCount returns the number of active connections.
func (p *Pool) ConnectionCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

// TotalTopicCount returns the total number of subscribed topics across all connections.
func (p *Pool) TotalTopicCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.topicCountLocked()
}

func (p *Pool) topicCountLocked() int {
	total := 0
	for _, conn := range p.conns {
		total += conn.TopicCount()
	}
	return total
}

// subscribeSingle subscribes a single topic to an available connection,
// opening a new connection when all existing ones are full.
func (p *Pool) subscribeSingle(ctx context.Context, topic *model.PubSubTopic) error {
	if p.hasTopicLocked(topic) {
		return nil
	}

	for _, conn := range p.conns {
		if conn.HasCapacity() {
			return conn.Subscribe([]*model.PubSubTopic{topic})
		}
	}

	if len(p.conns) >= p.maxConns {
		return errPoolFull
	}

	conn, err := p.dial(ctx, len(p.conns))
	if err != nil {
		return fmt.Errorf("creating new PubSub connection: %w", err)
	}

	p.conns = append(p.conns, conn)
	if p.runGroup != nil {
		p.startConnectionLocked(conn)
	}
	p.log.Info("Created new PubSub connection",
		"conn", conn.index, "total_connections", len(p.conns))

	return conn.Subscribe([]*model.PubSubTopic{topic})
}

func (p *Pool) hasTopicLocked(topic *model.PubSubTopic) bool {
	topicStr := topic.String()
	for _, conn := range p.conns {
		for _, connTopic := range conn.Topics() {
			if connTopic.String() == topicStr {
				return true
			}
		}
	}
	return false
}

func (p *Pool) runConnection(ctx context.Context, conn *Connection) error {
	backoff := time.Second
	const maxBackoff = 60 * time.Second

	for {
		err := conn.Run(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		p.log.Warn("PubSub connection lost, reconnecting",
			"conn", conn.index, "error", err, "backoff", backoff.Round(time.Second))

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}

		backoff = time.Duration(math.Min(float64(backoff*2), float64(maxBackoff)))

		newConn, err := p.reconnect(ctx, conn)
		if err != nil {
			p.log.Error("Reconnection failed", "conn", conn.index, "error", err)
			continue
		}

		// Continue the loop with the new connection; no extra goroutine spawned.
		conn = newConn
		backoff = time.Second
		p.log.Info("PubSub connection re-established", "conn", conn.index)
	}
}

// reconnect closes the old connection (which also closes its messages channel,
// terminating the old forwarder goroutine), creates a new connection, replaces
// it in the pool, starts a new forwarder, and re-subscribes all topics.
// It returns the new connection so the caller can continue using it directly,
// avoiding any extra goroutine spawning.
//
// The old connection stays in the pool while dialing, so topics may still be
// added to or removed from it; its topics are therefore read at the swap.
func (p *Pool) reconnect(ctx context.Context, oldConn *Connection) (*Connection, error) {
	// Close the old connection: closes the WebSocket and the messages channel,
	// which causes the old forwarder goroutine to exit.
	oldConn.Close()

	newConn, err := p.dial(ctx, oldConn.index)
	if err != nil {
		return nil, fmt.Errorf("dialing PubSub for reconnection: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	for i, c := range p.conns {
		if c == oldConn {
			p.conns[i] = newConn
			break
		}
	}
	p.startForwarder(ctx, newConn)

	if err := newConn.Subscribe(oldConn.Topics()); err != nil {
		return nil, fmt.Errorf("re-subscribing topics after reconnection: %w", err)
	}

	return newConn, nil
}

// startForwarder launches a goroutine that reads from a connection's messages
// channel and forwards them to the pool's merged fan-in channel.
// The goroutine exits when the messages channel is closed or the context is cancelled.
func (p *Pool) startForwarder(ctx context.Context, conn *Connection) {
	utils.SafeGo(func() {
		for {
			select {
			case msg, ok := <-conn.Messages():
				if !ok {
					return
				}
				select {
				case p.merged <- msg:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	})
}

func (p *Pool) routeMessages(ctx context.Context) error {
	for {
		select {
		case msg, ok := <-p.merged:
			if !ok {
				return nil
			}
			if p.handler != nil {
				p.handler.HandlePubSubMessage(ctx, msg)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *Pool) healthMonitor(ctx context.Context) error {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			p.mu.Lock()
			for _, conn := range p.conns {
				if !conn.IsConnected() {
					p.log.Warn("Connection is not connected",
						"conn", conn.index, "topics", conn.TopicCount())
				}
			}
			p.mu.Unlock()
		}
	}
}
