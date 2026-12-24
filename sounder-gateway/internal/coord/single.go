package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/getsounder/sounder-gateway/internal/archive"
	"github.com/getsounder/sounder-gateway/internal/protocol"
	"github.com/getsounder/sounder-gateway/internal/registry"
)

var ErrWorkerOffline = errors.New("worker offline")

// SingleNode keeps coordination in process for the one-gateway demo runtime.
// Worker leases and event replay are intentionally lost when the process exits.
type SingleNode struct {
	node string
	reg  *registry.Registry

	mu       sync.Mutex
	sequence map[string]int64
	rpcSeq   uint64
}

func NewSingleNode(node string, reg *registry.Registry) *SingleNode {
	return &SingleNode{node: node, reg: reg, sequence: make(map[string]int64)}
}

func (s *SingleNode) Ping(context.Context) error                      { return nil }
func (s *SingleNode) Register(context.Context, registry.Worker) error { return nil }
func (s *SingleNode) MarkUnregistered(context.Context, string)        {}
func (s *SingleNode) List(context.Context) ([]registry.Worker, error) { return s.reg.List(), nil }
func (s *SingleNode) IsLocal(owner string) bool                       { return owner == s.node }

func (s *SingleNode) Owner(_ context.Context, workerID string) (string, error) {
	if _, ok := s.reg.Conn(workerID); !ok {
		return "", fmt.Errorf("%w: %s", ErrWorkerOffline, workerID)
	}
	return s.node, nil
}

func (s *SingleNode) RelayRPC(ctx context.Context, workerID, method, path string, body json.RawMessage) (int, json.RawMessage, error) {
	conn, ok := s.reg.Conn(workerID)
	if !ok {
		return 0, nil, fmt.Errorf("%w: %s", ErrWorkerOffline, workerID)
	}
	s.mu.Lock()
	s.rpcSeq++
	id := fmt.Sprintf("%s-%d", s.node, s.rpcSeq)
	s.mu.Unlock()
	response, err := conn.Call(ctx, protocol.Frame{Kind: protocol.KindRPC, ID: id, Method: method, Path: path, Body: body})
	if err != nil {
		return 0, nil, err
	}
	return response.Status, response.Body, nil
}

func (s *SingleNode) PublishEvent(_ context.Context, workerID, sessionID string, payload json.RawMessage) (registry.Event, error) {
	if _, ok := s.reg.Conn(workerID); !ok {
		return registry.Event{}, fmt.Errorf("%w: %s", ErrWorkerOffline, workerID)
	}
	s.mu.Lock()
	s.sequence[workerID]++
	seq := s.sequence[workerID]
	s.mu.Unlock()
	return registry.Event{Seq: seq, SessionID: sessionID, Payload: append(json.RawMessage(nil), payload...)}, nil
}

func (s *SingleNode) Subscribe(ctx context.Context, workerID string, after int64) (<-chan registry.Event, error) {
	ch, cancel, ok := s.reg.Subscribe(workerID, after)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrWorkerOffline, workerID)
	}
	go func() {
		<-ctx.Done()
		cancel()
	}()
	return ch, nil
}

func (s *SingleNode) StoreSessionTurn(context.Context, string, string, string, archive.Turn) error {
	return errors.New("turn archive is disabled in single-node demo mode")
}

func (s *SingleNode) DeleteSessionTurns(context.Context, string, string) error { return nil }
