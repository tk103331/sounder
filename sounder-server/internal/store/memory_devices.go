package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// NewDeviceID 生成控制面的设备 ID（dev_ 前缀）。
func NewDeviceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("dev_%d", time.Now().UnixNano())
	}
	return "dev_" + hex.EncodeToString(b[:])
}

// DefaultDeviceName 在没有显式名字时给出一个可读的默认名。
func DefaultDeviceName(kind, workerID string) string {
	name := workerID
	if len(name) > 12 {
		name = name[:12]
	}
	switch kind {
	case "desktop-container":
		return "桌面容器 " + name
	case "desktop-process":
		return "桌面进程 " + name
	case "cloud":
		return "云端 Worker " + name
	case "mobile":
		return "移动端 " + name
	default:
		if kind == "" {
			return workerID
		}
		return kind + " " + name
	}
}

// ---------- 内存实现 ----------

func (m *Memory) EnsureDevice(d Device) (Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for id, dev := range m.devices {
		if dev.UserID != d.UserID || dev.WorkerID != d.WorkerID {
			continue
		}
		if d.Name != "" {
			dev.Name = d.Name
		}
		if d.Kind != "" {
			dev.Kind = d.Kind
		}
		if d.Form != "" {
			dev.Form = d.Form
		}
		if d.WorkerType != "" {
			dev.WorkerType = d.WorkerType
		}
		// A device's config mode is explicit on creation; reconnects keep user choice.
		if d.Platform != "" {
			dev.Platform = d.Platform
		}
		if d.Version != "" {
			dev.Version = d.Version
		}
		dev.LastSeenAt = now
		m.devices[id] = dev
		return dev, nil
	}

	if d.ID == "" {
		d.ID = NewDeviceID()
	}
	if d.Name == "" {
		d.Name = DefaultDeviceName(d.Kind, d.WorkerID)
	}
	if d.Kind == "" {
		d.Kind = "cloud"
	}
	if d.Form == "" {
		d.Form = "sandbox"
	}
	if d.WorkerType == "" {
		if d.Kind == "cloud" {
			d.WorkerType = "cloud-sandbox"
		} else {
			d.WorkerType = "personal-computer"
		}
	}
	if d.WorkerType == "personal-computer" && d.RemoteAccess && d.AccessPolicy == (DeviceAccessPolicy{}) {
		d.AccessPolicy = DeviceAccessPolicy{Desktop: true, Web: true, Mobile: true}
		d.InheritAccess = false
	}
	if !d.InheritAccess && d.AccessPolicy == (DeviceAccessPolicy{}) {
		d.InheritAccess = true
	}
	if d.ConfigMode == "" {
		d.ConfigMode = "shared"
	}
	d.InheritModels = d.ConfigMode == "shared"
	d.InheritMCP = d.ConfigMode == "shared"
	d.InheritSkills = d.ConfigMode == "shared"
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	d.LastSeenAt = now
	m.devices[d.ID] = d
	return d, nil
}

func (m *Memory) SetDeviceConfigMode(id, userID, mode string) error {
	if mode != "shared" && mode != "device" {
		return fmt.Errorf("invalid config mode")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return ErrNotFound
	}
	d.ConfigMode = mode
	d.InheritModels = mode == "shared"
	d.InheritMCP = mode == "shared"
	d.InheritSkills = mode == "shared"
	m.devices[id] = d
	return nil
}

func (m *Memory) SetDeviceConfigInheritance(id, userID string, models, mcp, skills bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return ErrNotFound
	}
	d.InheritModels, d.InheritMCP, d.InheritSkills = models, mcp, skills
	if models && mcp && skills {
		d.ConfigMode = "shared"
	} else {
		d.ConfigMode = "device"
	}
	m.devices[id] = d
	return nil
}

func (m *Memory) SetDeviceDefaultModel(id, userID, model string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return ErrNotFound
	}
	d.DefaultModel = model
	m.devices[id] = d
	return nil
}

func (m *Memory) SetDeviceApprovalMode(id, userID, mode string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return ErrNotFound
	}
	d.ApprovalMode = mode
	m.devices[id] = d
	return nil
}

func (m *Memory) GetAccountAgentConfig(userID string) (AccountAgentConfig, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, ok := m.agentConfigs[userID]
	if !ok {
		return emptyAccountAgentConfig(), nil
	}
	return cfg, nil
}

func (m *Memory) SetAccountAgentConfig(userID string, config AccountAgentConfig) error {
	if userID == "" {
		return ErrNotFound
	}
	if !json.Valid(config.Models) || !json.Valid(config.MCP) || !json.Valid(config.Skills) {
		return fmt.Errorf("invalid account agent config")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if config.ApprovalMode == "" {
		config.ApprovalMode = "standard"
	}
	m.agentConfigs[userID] = config
	return nil
}

func (m *Memory) SetDeviceRemoteAccess(id, userID string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	device, ok := m.devices[id]
	if !ok || device.UserID != userID {
		return ErrNotFound
	}
	if device.WorkerType != "personal-computer" {
		return fmt.Errorf("remote access can only be toggled for a personal computer")
	}
	device.RemoteAccess = enabled
	device.AccessPolicy.Web = enabled
	device.AccessPolicy.Mobile = enabled
	device.InheritAccess = false
	m.devices[id] = device
	return nil
}

func (m *Memory) SetDeviceAccessPolicy(id, userID string, inherit bool, policy DeviceAccessPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	device, ok := m.devices[id]
	if !ok || device.UserID != userID {
		return ErrNotFound
	}
	device.InheritAccess = inherit
	device.AccessPolicy = policy
	device.RemoteAccess = policy.Web || policy.Mobile
	m.devices[id] = device
	return nil
}

func (m *Memory) GetAccountDeviceAccess(userID string) (AccountDeviceAccess, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if access, ok := m.deviceAccess[userID]; ok {
		return access, nil
	}
	return DefaultAccountDeviceAccess(), nil
}

func (m *Memory) SetAccountDeviceAccess(userID string, access AccountDeviceAccess) error {
	if userID == "" {
		return ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deviceAccess[userID] = access
	return nil
}

func (m *Memory) ListDevices(userID string) ([]Device, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Device, 0, len(m.devices))
	for _, d := range m.devices {
		if d.UserID == userID {
			out = append(out, d)
			continue
		}
		if _, ok := m.shares[d.ID][userID]; ok {
			d.IsShared = true
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeenAt.After(out[j].LastSeenAt) })
	return out, nil
}

func (m *Memory) ShareDevice(id, ownerID, recipientID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != ownerID {
		return ErrNotFound
	}
	if recipientID == "" || recipientID == ownerID {
		return fmt.Errorf("recipient must be another user")
	}
	if m.shares[id] == nil {
		m.shares[id] = make(map[string]DeviceShare)
	}
	m.shares[id][recipientID] = DeviceShare{DeviceID: id, UserID: recipientID, CreatedAt: time.Now()}
	return nil
}

func (m *Memory) UnshareDevice(id, ownerID, recipientID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != ownerID {
		return ErrNotFound
	}
	if _, exists := m.shares[id][recipientID]; !exists {
		return ErrNotFound
	}
	delete(m.shares[id], recipientID)
	return nil
}

func (m *Memory) ListDeviceShares(id, ownerID string) ([]DeviceShare, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != ownerID {
		return nil, ErrNotFound
	}
	out := make([]DeviceShare, 0, len(m.shares[id]))
	for _, share := range m.shares[id] {
		out = append(out, share)
	}
	return out, nil
}

func (m *Memory) ListAllDevices() ([]Device, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Device, 0, len(m.devices))
	for _, d := range m.devices {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeenAt.After(out[j].LastSeenAt) })
	return out, nil
}

func (m *Memory) RenameDevice(id, userID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("name required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return ErrNotFound
	}
	d.Name = name
	m.devices[id] = d
	return nil
}

func (m *Memory) GetDevice(id, userID string) (Device, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return Device{}, ErrNotFound
	}
	return d, nil
}

func (m *Memory) DeleteDevice(id, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.devices[id]
	if !ok || d.UserID != userID {
		return ErrNotFound
	}
	delete(m.devices, id)
	delete(m.shares, id)
	return nil
}

// ---------- 内存配额 ----------

func (m *Memory) GetQuota(userID string) (Quota, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if q, ok := m.quotas[userID]; ok {
		return q, nil
	}
	return DefaultQuota(userID), nil
}

func (m *Memory) SetQuota(q Quota) error {
	if q.UserID == "" {
		return fmt.Errorf("userId required")
	}
	if q.MaxDevices <= 0 {
		q.MaxDevices = 1
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.quotas[q.UserID] = q
	return nil
}
