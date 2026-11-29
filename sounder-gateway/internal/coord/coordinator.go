// Package coord stores gateway-wide worker leases and events and relays RPCs
// between gateway instances. Redis is the live coordination layer; Postgres is
// the durable record used to recover worker state and event history.
package coord

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"

	"github.com/getsounder/sounder-gateway/internal/protocol"
	"github.com/getsounder/sounder-gateway/internal/registry"
)

const (
	workerPrefix = "sounder:workers:"
	streamPrefix = "sounder:events:"
	workerTTL    = 60 * time.Second
	eventTTL     = 24 * time.Hour
	eventLimit   = int64(512)
)

type Coordinator struct {
	redis *redis.Client
	db    *sql.DB
	node  string
	local *registry.Registry

	mu         sync.Mutex
	closed     bool
	relayReady atomic.Bool
}

func Open(ctx context.Context, redisAddr, redisPassword, dsn, node string, local *registry.Registry) (*Coordinator, error) {
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPassword, DB: 0})
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("connect redis: %w", err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(time.Hour)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		_ = rdb.Close()
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	c := &Coordinator{redis: rdb, db: db, node: node, local: local}
	if err := c.migrate(ctx); err != nil {
		_ = db.Close()
		_ = rdb.Close()
		return nil, err
	}
	return c, nil
}

func (c *Coordinator) migrate(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS gateway_workers (
 worker_id text PRIMARY KEY, gateway_id text NOT NULL, kind text NOT NULL DEFAULT '',
 version text NOT NULL DEFAULT '', pool text NOT NULL DEFAULT '', capacity integer NOT NULL DEFAULT 0,
 used integer NOT NULL DEFAULT 0, remote_addr text NOT NULL DEFAULT '', connected_at timestamptz NOT NULL,
 last_seen timestamptz NOT NULL, status text NOT NULL DEFAULT 'offline', last_seq bigint NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS gateway_workers_status_idx ON gateway_workers(status, last_seen DESC);
CREATE TABLE IF NOT EXISTS gateway_events (
 worker_id text NOT NULL, seq bigint NOT NULL, session_id text NOT NULL, payload jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(worker_id, seq)
);
CREATE INDEX IF NOT EXISTS gateway_events_created_idx ON gateway_events(created_at);
CREATE TABLE IF NOT EXISTS session_turns (
 worker_id text NOT NULL, session_id text NOT NULL,
 turn_id text NOT NULL, turn_no bigint NOT NULL, status text NOT NULL DEFAULT 'archived',
 started_at timestamptz NOT NULL, completed_at timestamptz NOT NULL,
 user_input text NOT NULL DEFAULT '', final_output text NOT NULL DEFAULT '', model text NOT NULL DEFAULT '',
 input_tokens bigint, output_tokens bigint, total_tokens bigint, cache_read_tokens bigint, cache_write_tokens bigint,
 token_usage_status text NOT NULL DEFAULT 'unknown', message_count integer NOT NULL DEFAULT 0,
 tool_call_count integer NOT NULL DEFAULT 0, model_call_count integer NOT NULL DEFAULT 0,
 archive_key text NOT NULL, archive_size bigint NOT NULL DEFAULT 0, archive_checksum text NOT NULL DEFAULT '',
 archive_format_version integer NOT NULL DEFAULT 1, archived_at timestamptz NOT NULL DEFAULT now(),
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(worker_id,session_id,turn_id), UNIQUE(session_id,turn_no) DEFERRABLE INITIALLY DEFERRED,
 CHECK(status IN ('pending','archived','failed')),
 CHECK(token_usage_status IN ('unknown','partial','complete'))
);
CREATE INDEX IF NOT EXISTS session_turns_recent_idx ON session_turns(session_id,turn_no DESC) WHERE status='archived';
`)
	if err != nil {
		return fmt.Errorf("migrate gateway state: %w", err)
	}
	return nil
}

func (c *Coordinator) Ping(ctx context.Context) error {
	if err := c.redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	if err := c.db.PingContext(ctx); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	if !c.relayReady.Load() {
		return errors.New("redis RPC relay subscription is not ready")
	}
	return nil
}

func (c *Coordinator) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, w := range c.local.List() {
		c.Unregister(ctx, w.ID)
	}
	return errors.Join(c.redis.Close(), c.db.Close())
}

func (c *Coordinator) Register(ctx context.Context, w registry.Worker) error {
	w.LastSeen = time.Now().UTC()
	raw, err := json.Marshal(workerRecord{Worker: w, GatewayID: c.node})
	if err != nil {
		return err
	}
	if err = c.redis.Set(ctx, workerKey(w.ID), raw, workerTTL).Err(); err != nil {
		return fmt.Errorf("publish worker lease: %w", err)
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO gateway_workers
(worker_id,gateway_id,kind,version,pool,capacity,used,remote_addr,connected_at,last_seen,status)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'online')
ON CONFLICT(worker_id) DO UPDATE SET gateway_id=EXCLUDED.gateway_id, kind=EXCLUDED.kind,
version=EXCLUDED.version, pool=EXCLUDED.pool, capacity=EXCLUDED.capacity, used=EXCLUDED.used,
remote_addr=EXCLUDED.remote_addr, connected_at=EXCLUDED.connected_at, last_seen=EXCLUDED.last_seen,status='online'`,
		w.ID, c.node, w.Kind, w.Version, w.Pool, w.Capacity, w.Used, w.RemoteAddr, w.ConnectedAt, w.LastSeen)
	if err != nil {
		c.Unregister(ctx, w.ID)
		return fmt.Errorf("persist worker registration: %w", err)
	}
	return nil
}

func (c *Coordinator) Unregister(ctx context.Context, id string) {
	key := workerKey(id)
	_ = c.redis.Eval(ctx, `if redis.call('GET',KEYS[1]) then local v=cjson.decode(redis.call('GET',KEYS[1])); if v.gatewayId==ARGV[1] then return redis.call('DEL',KEYS[1]) end end; return 0`, []string{key}, c.node).Err()
	_, _ = c.db.ExecContext(ctx, `UPDATE gateway_workers SET status='offline',last_seen=now() WHERE worker_id=$1 AND gateway_id=$2`, id, c.node)
}

func (c *Coordinator) Refresh(ctx context.Context, workers []registry.Worker) {
	for _, w := range workers {
		w.LastSeen = time.Now().UTC()
		raw, err := json.Marshal(workerRecord{Worker: w, GatewayID: c.node})
		if err != nil {
			continue
		}
		key := workerKey(w.ID)
		// A previous instance must never overwrite a newer owner's lease.
		_, err = c.redis.Eval(ctx, `local old=redis.call('GET',KEYS[1]); if old then local v=cjson.decode(old); if v.gatewayId~=ARGV[1] then return 0 end end; redis.call('SET',KEYS[1],ARGV[2],'EX',ARGV[3]); return 1`, []string{key}, c.node, raw, int(workerTTL.Seconds())).Result()
		if err != nil {
			continue
		}
		_, _ = c.db.ExecContext(ctx, `UPDATE gateway_workers SET used=$3,last_seen=now(),status='online' WHERE worker_id=$1 AND gateway_id=$2`, w.ID, c.node, w.Used)
	}
}

func (c *Coordinator) MarkUnregistered(ctx context.Context, id string) {
	c.Unregister(ctx, id)
}

func (c *Coordinator) MarkExpired(ctx context.Context) {
	_, _ = c.db.ExecContext(ctx, `UPDATE gateway_workers SET status='offline' WHERE status='online' AND last_seen < now() - interval '90 seconds'`)
}

func (c *Coordinator) List(ctx context.Context) ([]registry.Worker, error) {
	var cursor uint64
	out := make([]registry.Worker, 0)
	for {
		keys, next, err := c.redis.Scan(ctx, cursor, workerPrefix+"*", 200).Result()
		if err != nil {
			return nil, err
		}
		if len(keys) > 0 {
			values, err := c.redis.MGet(ctx, keys...).Result()
			if err != nil {
				return nil, err
			}
			for _, value := range values {
				text, ok := value.(string)
				if !ok {
					continue
				}
				var rec workerRecord
				if json.Unmarshal([]byte(text), &rec) == nil {
					out = append(out, rec.Worker)
				}
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

func (c *Coordinator) Owner(ctx context.Context, id string) (string, error) {
	raw, err := c.redis.Get(ctx, workerKey(id)).Bytes()
	if err != nil {
		return "", err
	}
	var rec workerRecord
	if err = json.Unmarshal(raw, &rec); err != nil {
		return "", err
	}
	return rec.GatewayID, nil
}

type rpcMessage struct {
	ID     string          `json:"id"`
	Worker string          `json:"worker"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
}
type rpcReply struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func (c *Coordinator) RelayRPC(ctx context.Context, workerID, method, path string, body json.RawMessage) (int, json.RawMessage, error) {
	id := fmt.Sprintf("%s-%d", c.node, time.Now().UnixNano())
	replyChannel := "sounder:rpc:reply:" + id
	sub := c.redis.Subscribe(ctx, replyChannel)
	defer sub.Close()
	if _, err := sub.Receive(ctx); err != nil {
		return 0, nil, err
	}
	msg, _ := json.Marshal(rpcMessage{ID: id, Worker: workerID, Method: method, Path: path, Body: body})
	owner, err := c.Owner(ctx, workerID)
	if err != nil {
		return 0, nil, fmt.Errorf("worker offline: %w", err)
	}
	if err = c.redis.Publish(ctx, "sounder:rpc:node:"+owner, msg).Err(); err != nil {
		return 0, nil, err
	}
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case m := <-sub.Channel():
		var out rpcReply
		if err := json.Unmarshal([]byte(m.Payload), &out); err != nil {
			return 0, nil, err
		}
		if out.Error != "" {
			return 0, out.Body, errors.New(out.Error)
		}
		return out.Status, out.Body, nil
	}
}

// ServeRPC receives requests addressed to this gateway and executes them only
// against tunnels held by this process.
func (c *Coordinator) ServeRPC(ctx context.Context) error {
	pubsub := c.redis.Subscribe(ctx, "sounder:rpc:node:"+c.node)
	defer pubsub.Close()
	if _, err := pubsub.Receive(ctx); err != nil {
		return err
	}
	c.relayReady.Store(true)
	defer c.relayReady.Store(false)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-pubsub.Channel():
			if !ok {
				return errors.New("redis rpc subscription closed")
			}
			var req rpcMessage
			if json.Unmarshal([]byte(msg.Payload), &req) != nil {
				continue
			}
			go c.executeRPC(ctx, req)
		}
	}
}

// RunRPC restores the per-instance relay subscription after transient Redis
// failures instead of leaving the process healthy without cross-instance RPC.
func (c *Coordinator) RunRPC(ctx context.Context) {
	for ctx.Err() == nil {
		if err := c.ServeRPC(ctx); err != nil && ctx.Err() == nil {
			log.Printf("redis RPC relay subscription failed: %v", err)
			time.Sleep(time.Second)
		}
	}
}

func (c *Coordinator) executeRPC(ctx context.Context, req rpcMessage) {
	conn, ok := c.local.Conn(req.Worker)
	reply := rpcReply{}
	if !ok {
		reply.Error = "worker tunnel not held by gateway owner"
	} else {
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		resp, err := conn.Call(callCtx, protocol.Frame{Kind: protocol.KindRPC, ID: req.ID, Method: req.Method, Path: req.Path, Body: req.Body})
		if err != nil {
			reply.Error = err.Error()
		} else {
			reply.Status, reply.Body = resp.Status, resp.Body
		}
	}
	raw, _ := json.Marshal(reply)
	_ = c.redis.Publish(ctx, "sounder:rpc:reply:"+req.ID, raw).Err()
}

func (c *Coordinator) PublishEvent(ctx context.Context, workerID, sessionID string, payload json.RawMessage) (registry.Event, error) {
	owner, err := c.Owner(ctx, workerID)
	if err != nil {
		return registry.Event{}, err
	}
	if owner != c.node {
		return registry.Event{}, fmt.Errorf("worker %s tunnel ownership moved to gateway %s", workerID, owner)
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return registry.Event{}, err
	}
	var seq int64
	err = tx.QueryRowContext(ctx, `UPDATE gateway_workers SET last_seq=last_seq+1,last_seen=now() WHERE worker_id=$1 AND gateway_id=$2 RETURNING last_seq`, workerID, c.node).Scan(&seq)
	if err != nil {
		_ = tx.Rollback()
		return registry.Event{}, err
	}
	ev := registry.Event{Seq: seq, SessionID: sessionID, Payload: append(json.RawMessage(nil), payload...)}
	if _, err = tx.ExecContext(ctx, `INSERT INTO gateway_events(worker_id,seq,session_id,payload) VALUES($1,$2,$3,$4)`, workerID, seq, sessionID, payload); err != nil {
		_ = tx.Rollback()
		return registry.Event{}, err
	}
	if err = tx.Commit(); err != nil {
		return registry.Event{}, err
	}
	_, err = c.redis.XAdd(ctx, &redis.XAddArgs{Stream: streamKey(workerID), MaxLen: eventLimit, Approx: true, Values: map[string]any{
		"seq": seq, "sessionId": sessionID, "payload": string(payload),
	}}).Result()
	if err != nil {
		return ev, fmt.Errorf("persist event stream: %w", err)
	}
	if err = c.redis.Expire(ctx, streamKey(workerID), eventTTL).Err(); err != nil {
		return ev, fmt.Errorf("set event stream expiry: %w", err)
	}
	return ev, nil
}

// Subscribe replays durable Postgres events before tailing the Redis stream.
// Full session history is stored by Workers in MinIO and served by the Worker API.
func (c *Coordinator) Subscribe(ctx context.Context, workerID string, after int64) (<-chan registry.Event, error) {
	out := make(chan registry.Event, 256)
	rows, err := c.db.QueryContext(ctx, `SELECT seq,session_id,payload FROM gateway_events WHERE worker_id=$1 AND seq>$2 ORDER BY seq`, workerID, after)
	if err != nil {
		return nil, err
	}
	go func() {
		defer close(out)
		defer rows.Close()
		last := after
		for rows.Next() {
			var ev registry.Event
			if err := rows.Scan(&ev.Seq, &ev.SessionID, &ev.Payload); err != nil {
				log.Printf("replay gateway events for worker %s: %v", workerID, err)
				return
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
			last = ev.Seq
		}
		if err := rows.Err(); err != nil {
			if ctx.Err() == nil {
				log.Printf("replay gateway events for worker %s: %v", workerID, err)
			}
			return
		}
		// Start at 0-0 to close the gap between the SQL snapshot and XREAD;
		// events already sent from Postgres are discarded by their sequence.
		cursor := "0-0"
		for ctx.Err() == nil {
			streams, err := c.redis.XRead(ctx, &redis.XReadArgs{Streams: []string{streamKey(workerID), cursor}, Count: 100, Block: 15 * time.Second}).Result()
			if errors.Is(err, redis.Nil) {
				continue
			}
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				time.Sleep(250 * time.Millisecond)
				continue
			}
			for _, stream := range streams {
				for _, message := range stream.Messages {
					cursor = message.ID
					ev, err := parseEvent(message.Values)
					if err != nil || ev.Seq <= last {
						continue
					}
					select {
					case out <- ev:
						last = ev.Seq
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return out, nil
}

func parseEvent(values map[string]any) (registry.Event, error) {
	var ev registry.Event
	switch v := values["seq"].(type) {
	case int64:
		ev.Seq = v
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return ev, err
		}
		ev.Seq = n
	default:
		n, err := strconv.ParseInt(fmt.Sprint(v), 10, 64)
		if err != nil {
			return ev, err
		}
		ev.Seq = n
	}
	ev.SessionID = fmt.Sprint(values["sessionId"])
	ev.Payload = json.RawMessage(fmt.Sprint(values["payload"]))
	if !json.Valid(ev.Payload) {
		return ev, errors.New("invalid event payload")
	}
	return ev, nil
}

type workerRecord struct {
	registry.Worker
	GatewayID string `json:"gatewayId"`
}

func workerKey(id string) string { return workerPrefix + id }
func streamKey(id string) string { return streamPrefix + id }

func (c *Coordinator) NodeID() string            { return c.node }
func (c *Coordinator) IsLocal(owner string) bool { return owner == c.node }
