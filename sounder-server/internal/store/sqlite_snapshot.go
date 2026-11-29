package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// SQLiteSnapshot persists the demo store as one SQLite snapshot. The demo is
// single-process and low-write; production deployments should use Postgres.
type SQLiteSnapshot struct {
	*Memory
	Auth   *MemoryAuth
	db     *sql.DB
	saveMu sync.Mutex
}

type memorySnapshot struct {
	Sessions     map[string]Session                `json:"sessions"`
	Devices      map[string]Device                 `json:"devices"`
	Shares       map[string]map[string]DeviceShare `json:"shares"`
	Quotas       map[string]Quota                  `json:"quotas"`
	AgentConfigs map[string]AccountAgentConfig     `json:"agentConfigs"`
	DeviceAccess map[string]AccountDeviceAccess    `json:"deviceAccess"`
	Auth         authSnapshot                      `json:"auth"`
}

type authSnapshot struct {
	Users         map[string]User        `json:"users"`
	Identities    map[string]Identity    `json:"identities"`
	Passwords     map[string]string      `json:"passwords"`
	Sessions      map[string]AuthSession `json:"sessions"`
	SessionHashes map[string][]byte      `json:"sessionHashes"`
	Tokens        map[string]AuthToken   `json:"tokens"`
	TokenHashes   map[string][]byte      `json:"tokenHashes"`
	Audits        []AuditEvent           `json:"audits"`
}

func NewSQLiteSnapshot(path string) (*SQLiteSnapshot, error) {
	if path == "" {
		return nil, errors.New("SQLite database path is required")
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create SQLite data directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open SQLite demo database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS demo_state (id INTEGER PRIMARY KEY CHECK(id=1), payload BLOB NOT NULL);`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize SQLite demo database: %w", err)
	}
	if path != ":memory:" {
		if err := os.Chmod(path, 0o600); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("protect SQLite demo database: %w", err)
		}
		if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("enable SQLite WAL: %w", err)
		}
	}
	memory := NewMemory()
	var payload []byte
	err = db.QueryRow(`SELECT payload FROM demo_state WHERE id=1`).Scan(&payload)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = db.Close()
		return nil, fmt.Errorf("read SQLite demo state: %w", err)
	}
	auth := NewMemoryAuth()
	if err == nil {
		var snapshot memorySnapshot
		if err := json.Unmarshal(payload, &snapshot); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("decode SQLite demo state: %w", err)
		}
		memory.data = nonNilMap(snapshot.Sessions)
		memory.devices = nonNilMap(snapshot.Devices)
		memory.shares = nonNilMap(snapshot.Shares)
		memory.quotas = nonNilMap(snapshot.Quotas)
		memory.agentConfigs = nonNilMap(snapshot.AgentConfigs)
		memory.deviceAccess = nonNilMap(snapshot.DeviceAccess)
		auth = restoreAuth(snapshot.Auth)
	}
	return &SQLiteSnapshot{Memory: memory, Auth: auth, db: db}, nil
}

func (s *SQLiteSnapshot) Kind() string { return "sqlite" }

func (s *SQLiteSnapshot) Save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.Memory.mu.RLock()
	snapshot := memorySnapshot{
		Sessions: cloneMap(s.Memory.data), Devices: cloneMap(s.Memory.devices),
		Shares: cloneMap(s.Memory.shares), Quotas: cloneMap(s.Memory.quotas),
		AgentConfigs: cloneMap(s.Memory.agentConfigs), DeviceAccess: cloneMap(s.Memory.deviceAccess),
	}
	s.Memory.mu.RUnlock()
	snapshot.Auth = snapshotAuth(s.Auth)
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode SQLite demo authentication state: %w", err)
	}
	if _, err := s.db.Exec(`INSERT INTO demo_state(id,payload) VALUES(1,$1) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`, payload); err != nil {
		return fmt.Errorf("save SQLite demo state: %w", err)
	}
	return nil
}

func snapshotAuth(auth *MemoryAuth) authSnapshot {
	auth.mu.RLock()
	defer auth.mu.RUnlock()
	state := authSnapshot{
		Users: cloneMap(auth.users), Identities: cloneMap(auth.identities), Passwords: cloneMap(auth.passwords),
		Sessions: cloneMap(auth.sessions), SessionHashes: make(map[string][]byte, len(auth.sessions)),
		Tokens: cloneMap(auth.tokens), TokenHashes: make(map[string][]byte, len(auth.tokens)),
		Audits: append([]AuditEvent(nil), auth.audits...),
	}
	for id, session := range auth.sessions {
		state.SessionHashes[id] = append([]byte(nil), session.TokenHash...)
	}
	for id, token := range auth.tokens {
		state.TokenHashes[id] = append([]byte(nil), token.TokenHash...)
	}
	return state
}

func restoreAuth(state authSnapshot) *MemoryAuth {
	auth := NewMemoryAuth()
	auth.users = nonNilMap(state.Users)
	auth.identities = nonNilMap(state.Identities)
	auth.passwords = nonNilMap(state.Passwords)
	auth.sessions = nonNilMap(state.Sessions)
	auth.tokens = nonNilMap(state.Tokens)
	auth.audits = append([]AuditEvent(nil), state.Audits...)
	for id, user := range auth.users {
		if user.Email != "" {
			auth.byEmail[emailKey(user.Email)] = id
		}
	}
	for id, session := range auth.sessions {
		session.TokenHash = append([]byte(nil), state.SessionHashes[id]...)
		auth.sessions[id] = session
		if len(session.TokenHash) > 0 {
			auth.byHash[string(session.TokenHash)] = id
		}
	}
	for id, token := range auth.tokens {
		token.TokenHash = append([]byte(nil), state.TokenHashes[id]...)
		auth.tokens[id] = token
		if len(token.TokenHash) > 0 {
			auth.tokenHash[string(token.TokenHash)] = id
		}
	}
	return auth
}

func (s *SQLiteSnapshot) Close() error {
	saveErr := s.Save()
	closeErr := s.db.Close()
	return errors.Join(saveErr, closeErr)
}

func cloneMap[K comparable, V any](src map[K]V) map[K]V {
	if src == nil {
		return nil
	}
	dst := make(map[K]V, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func nonNilMap[K comparable, V any](value map[K]V) map[K]V {
	if value == nil {
		return make(map[K]V)
	}
	return value
}
