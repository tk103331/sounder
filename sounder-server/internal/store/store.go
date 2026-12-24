// Package store 是控制面的会话元数据与用户身份存储。
// M0 用内存实现；接 PostgreSQL 时只需换一个实现。
package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"
)

var ErrNotFound = errors.New("not found")

type SessionTurn struct {
	WorkerID             string    `json:"workerId"`
	SessionID            string    `json:"sessionId"`
	TurnID               string    `json:"turnId"`
	TurnNo               int64     `json:"turnNo"`
	Status               string    `json:"status"`
	StartedAt            time.Time `json:"startedAt"`
	CompletedAt          time.Time `json:"completedAt"`
	UserInput            string    `json:"userInput"`
	FinalOutput          string    `json:"finalOutput"`
	Model                string    `json:"model,omitempty"`
	InputTokens          *int64    `json:"inputTokens,omitempty"`
	OutputTokens         *int64    `json:"outputTokens,omitempty"`
	TotalTokens          *int64    `json:"totalTokens,omitempty"`
	CacheReadTokens      *int64    `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens     *int64    `json:"cacheWriteTokens,omitempty"`
	TokenUsageStatus     string    `json:"tokenUsageStatus"`
	MessageCount         int       `json:"messageCount"`
	ToolCallCount        int       `json:"toolCallCount"`
	ModelCallCount       int       `json:"modelCallCount"`
	ArchiveKey           string    `json:"archiveKey"`
	ArchiveSize          int64     `json:"archiveSize"`
	ArchiveChecksum      string    `json:"archiveChecksum"`
	ArchiveFormatVersion int       `json:"archiveFormatVersion"`
	ArchivedAt           time.Time `json:"archivedAt"`
}

type SessionTurnReader interface {
	ListRecentSessionTurns(ctx context.Context, sessionID string, limit int) ([]SessionTurn, error)
	ListRecentSessionTurnsByMessageCount(ctx context.Context, sessionID string, messageLimit int) ([]SessionTurn, error)
}

type Session struct {
	ID        string    `json:"id"`
	OwnerID   string    `json:"ownerId,omitempty"`
	WorkerID  string    `json:"workerId"`
	Model     string    `json:"model"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type Store interface {
	Create(s Session) error
	Get(id string) (Session, error)
	// GetOwned 只在会话属于 ownerID 时返回；否则返回 ErrNotFound。
	GetOwned(id, ownerID string) (Session, error)
	List() []Session
	ListByOwner(ownerID string) []Session
	UpdateState(id, state string) error
	UpdateModel(id, model string) error
	ListByState(state string) []Session
	Delete(id string) error
	DeleteByOwner(ownerID string) error
	// DeleteByWorker 删除某个设备上的会话（设备被删除时调用，避免留下无法访问的记录）。
	DeleteByWorker(workerID, ownerID string) error

	// 设备 = 一个 Worker 运行环境（桌面 container / 桌面 process / 云端容器）。
	EnsureDevice(d Device) (Device, error)
	ListDevices(userID string) ([]Device, error)
	ListAllDevices() ([]Device, error)
	RenameDevice(id, userID, name string) error
	GetDevice(id, userID string) (Device, error)
	DeleteDevice(id, userID string) error
	ShareDevice(id, ownerID, recipientID string) error
	UnshareDevice(id, ownerID, recipientID string) error
	ListDeviceShares(id, ownerID string) ([]DeviceShare, error)
	SetDeviceRemoteAccess(id, userID string, enabled bool) error
	SetDeviceAccessPolicy(id, userID string, inherit bool, policy DeviceAccessPolicy) error
	GetAccountDeviceAccess(userID string) (AccountDeviceAccess, error)
	SetAccountDeviceAccess(userID string, access AccountDeviceAccess) error
	SetDeviceConfigMode(id, userID, mode string) error
	SetDeviceConfigInheritance(id, userID string, models, mcp, skills bool) error
	SetDeviceDefaultModel(id, userID, model string) error
	SetDeviceApprovalMode(id, userID, mode string) error
	GetAccountAgentConfig(userID string) (AccountAgentConfig, error)
	SetAccountAgentConfig(userID string, config AccountAgentConfig) error

	// 配额：云端设备数量与单设备规格。桌面本地设备不受 max_devices 限制。
	GetQuota(userID string) (Quota, error)
	SetQuota(q Quota) error
}

// Quota 是单个用户的资源配额。
type Quota struct {
	UserID       string `json:"userId,omitempty"`
	MaxDevices   int    `json:"maxDevices"`   // 云端设备上限
	DeviceCPU    int    `json:"deviceCpu"`    // 单设备 vCPU
	DeviceMemMB  int    `json:"deviceMemMb"`  // 单设备内存
	DeviceDiskGB int    `json:"deviceDiskGb"` // 单设备磁盘
}

// DefaultQuota 是新用户的默认配额：默认只允许一个云端设备。
func DefaultQuota(userID string) Quota {
	return Quota{
		UserID:       userID,
		MaxDevices:   1,
		DeviceCPU:    2,
		DeviceMemMB:  4096,
		DeviceDiskGB: 20,
	}
}

// Device 是用户与 Worker 运行环境的绑定关系。
// 在线状态不在库里，读取时用网关的 worker 列表实时合并。
type Device struct {
	ID            string             `json:"id"`
	UserID        string             `json:"userId"`
	WorkerID      string             `json:"workerId"`
	Name          string             `json:"name"`
	Kind          string             `json:"kind"`       // desktop-container | desktop-process | cloud
	WorkerType    string             `json:"workerType"` // cloud-sandbox | personal-computer | local-sandbox
	RemoteAccess  bool               `json:"remoteAccess,omitempty"`
	InheritAccess bool               `json:"inheritAccess"`
	AccessPolicy  DeviceAccessPolicy `json:"accessPolicy"`
	ConfigMode    string             `json:"configMode"` // shared | device
	InheritModels bool               `json:"inheritModels"`
	InheritMCP    bool               `json:"inheritMcp"`
	InheritSkills bool               `json:"inheritSkills"`
	DefaultModel  string             `json:"defaultModel,omitempty"`
	ApprovalMode  string             `json:"approvalMode,omitempty"`
	Form          string             `json:"form"` // computer（提交镜像持久化）| sandbox（挂载目录持久化）
	Platform      string             `json:"platform"`
	Version       string             `json:"version"`
	LastSeenAt    time.Time          `json:"lastSeenAt"`
	CreatedAt     time.Time          `json:"createdAt"`
	IsShared      bool               `json:"isShared,omitempty"`
}

// DeviceAccessPolicy controls which client types may open a device.
type DeviceAccessPolicy struct {
	Desktop bool `json:"desktop"`
	Web     bool `json:"web"`
	Mobile  bool `json:"mobile"`
}

// AccountDeviceAccess supplies defaults by device category. Empty/default account
// settings allow all clients for sandboxes and only desktop for personal computers.
type AccountDeviceAccess struct {
	Sandbox          DeviceAccessPolicy `json:"sandbox"`
	PersonalComputer DeviceAccessPolicy `json:"personalComputer"`
}

func DefaultAccountDeviceAccess() AccountDeviceAccess {
	return AccountDeviceAccess{
		Sandbox:          DeviceAccessPolicy{Desktop: true, Web: true, Mobile: true},
		PersonalComputer: DeviceAccessPolicy{Desktop: true},
	}
}

type AccountAgentConfig struct {
	Model        string          `json:"model"`
	ApprovalMode string          `json:"approvalMode"`
	Models       json.RawMessage `json:"models"`
	MCP          json.RawMessage `json:"mcp"`
	Skills       json.RawMessage `json:"skills"`
}

func emptyAccountAgentConfig() AccountAgentConfig {
	return AccountAgentConfig{
		ApprovalMode: "standard",
		Models:       json.RawMessage(`{"providers":{}}`),
		MCP:          json.RawMessage(`{"mcpServers":{}}`),
		Skills:       json.RawMessage(`[]`),
	}
}

type DeviceShare struct {
	DeviceID    string    `json:"deviceId"`
	UserID      string    `json:"userId"`
	Email       string    `json:"email,omitempty"`
	DisplayName string    `json:"displayName,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

type Memory struct {
	mu           sync.RWMutex
	data         map[string]Session
	devices      map[string]Device
	shares       map[string]map[string]DeviceShare
	quotas       map[string]Quota
	agentConfigs map[string]AccountAgentConfig
	deviceAccess map[string]AccountDeviceAccess
}

// Kind 供 /v1/meta 展示当前存储实现。
func (m *Memory) Kind() string { return "memory" }

func NewMemory() *Memory {
	return &Memory{
		data:         make(map[string]Session),
		devices:      make(map[string]Device),
		shares:       make(map[string]map[string]DeviceShare),
		quotas:       make(map[string]Quota),
		agentConfigs: make(map[string]AccountAgentConfig),
		deviceAccess: make(map[string]AccountDeviceAccess),
	}
}

func (m *Memory) Create(s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[s.ID]; ok {
		return errors.New("session already exists")
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now()
	}
	s.UpdatedAt = s.CreatedAt
	if s.State == "" {
		s.State = "created"
	}
	m.data[s.ID] = s
	return nil
}

func (m *Memory) Get(id string) (Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.data[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return s, nil
}

func (m *Memory) GetOwned(id, ownerID string) (Session, error) {
	s, err := m.Get(id)
	if err != nil {
		return Session{}, err
	}
	if s.OwnerID != ownerID {
		return Session{}, ErrNotFound
	}
	return s, nil
}

func (m *Memory) List() []Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Session, 0, len(m.data))
	for _, s := range m.data {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (m *Memory) ListByOwner(ownerID string) []Session {
	all := m.List()
	out := make([]Session, 0, len(all))
	for _, s := range all {
		if s.OwnerID == ownerID {
			out = append(out, s)
		}
	}
	return out
}

func (m *Memory) UpdateState(id, state string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data[id]
	if !ok {
		return ErrNotFound
	}
	s.State = state
	s.UpdatedAt = time.Now()
	m.data[id] = s
	return nil
}

func (m *Memory) UpdateModel(id, model string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data[id]
	if !ok {
		return ErrNotFound
	}
	s.Model = model
	s.UpdatedAt = time.Now()
	m.data[id] = s
	return nil
}

func (m *Memory) ListByState(state string) []Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Session, 0)
	for _, s := range m.data {
		if s.State == state {
			out = append(out, s)
		}
	}
	return out
}

func (m *Memory) DeleteByWorker(workerID, ownerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.data {
		if s.WorkerID == workerID && (ownerID == "" || s.OwnerID == ownerID) {
			delete(m.data, id)
		}
	}
	return nil
}

func (m *Memory) DeleteByOwner(ownerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.data {
		if s.OwnerID == ownerID {
			delete(m.data, id)
		}
	}
	return nil
}

func (m *Memory) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[id]; !ok {
		return ErrNotFound
	}
	delete(m.data, id)
	return nil
}
