package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func (p *Postgres) EnsureDevice(d Device) (Device, error) {
	now := time.Now()
	if d.ID == "" {
		d.ID = NewDeviceID()
	}
	if d.Name == "" {
		d.Name = DefaultDeviceName(d.Kind, d.WorkerID)
	}
	if d.Kind == "" {
		d.Kind = "cloud"
	}

	const q = `
INSERT INTO devices (id, user_id, worker_id, name, kind, worker_type, remote_access, config_mode, default_model, form, platform, version, last_seen_at, created_at, inherit_models, inherit_mcp, inherit_skills, inherit_access, access_policy)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13, $14, $14, $14, $15, $16::jsonb)
ON CONFLICT (user_id, worker_id) DO UPDATE SET
    last_seen_at = EXCLUDED.last_seen_at,
    name = CASE WHEN devices.name = '' THEN EXCLUDED.name ELSE devices.name END,
    kind = CASE WHEN EXCLUDED.kind = '' THEN devices.kind ELSE EXCLUDED.kind END,
    worker_type = CASE WHEN EXCLUDED.worker_type = '' THEN devices.worker_type ELSE EXCLUDED.worker_type END,
    remote_access = CASE WHEN EXCLUDED.worker_type = '' THEN devices.remote_access ELSE EXCLUDED.remote_access END,
    form = CASE WHEN EXCLUDED.form = '' THEN devices.form ELSE EXCLUDED.form END,
    platform = CASE WHEN EXCLUDED.platform = '' THEN devices.platform ELSE EXCLUDED.platform END,
    version = CASE WHEN EXCLUDED.version = '' THEN devices.version ELSE EXCLUDED.version END
 RETURNING id, user_id, worker_id, name, kind, worker_type, remote_access, config_mode, default_model, approval_mode, form, platform, version, last_seen_at, created_at, inherit_models, inherit_mcp, inherit_skills, inherit_access, access_policy`

	out := d
	if out.Form == "" {
		out.Form = "sandbox"
	}
	if out.ConfigMode == "" {
		out.ConfigMode = "shared"
	}
	inherits := out.ConfigMode == "shared"
	if out.WorkerType == "" {
		if out.Kind == "cloud" {
			out.WorkerType = "cloud-sandbox"
		} else {
			out.WorkerType = "personal-computer"
		}
	}
	if out.WorkerType == "personal-computer" && out.RemoteAccess && out.AccessPolicy == (DeviceAccessPolicy{}) {
		out.AccessPolicy = DeviceAccessPolicy{Desktop: true, Web: true, Mobile: true}
		out.InheritAccess = false
	}
	if !out.InheritAccess && out.AccessPolicy == (DeviceAccessPolicy{}) {
		out.InheritAccess = true
	}
	policyJSON, _ := json.Marshal(out.AccessPolicy)
	var savedPolicy []byte
	err := p.db.QueryRow(q, d.ID, d.UserID, d.WorkerID, d.Name, d.Kind, out.WorkerType, out.RemoteAccess, out.ConfigMode, out.DefaultModel, out.Form, d.Platform, d.Version, now, inherits, out.InheritAccess, policyJSON).
		Scan(&out.ID, &out.UserID, &out.WorkerID, &out.Name, &out.Kind, &out.WorkerType, &out.RemoteAccess, &out.ConfigMode, &out.DefaultModel, &out.ApprovalMode, &out.Form, &out.Platform, &out.Version, &out.LastSeenAt, &out.CreatedAt, &out.InheritModels, &out.InheritMCP, &out.InheritSkills, &out.InheritAccess, &savedPolicy)
	if err != nil {
		return Device{}, err
	}
	_ = json.Unmarshal(savedPolicy, &out.AccessPolicy)
	return out, nil
}

func (p *Postgres) ListDevices(userID string) ([]Device, error) {
	const q = `
SELECT id, user_id, worker_id, name, kind, worker_type, remote_access, config_mode, default_model, approval_mode, form, platform, version, last_seen_at, created_at, inherit_models, inherit_mcp, inherit_skills, inherit_access, access_policy, false AS is_shared
FROM devices WHERE user_id = $1
UNION ALL
SELECT d.id, d.user_id, d.worker_id, d.name, d.kind, d.worker_type, d.remote_access, d.config_mode, d.default_model, d.approval_mode, d.form, d.platform, d.version, d.last_seen_at, d.created_at, d.inherit_models, d.inherit_mcp, d.inherit_skills, d.inherit_access, d.access_policy,
       true AS is_shared
FROM devices d JOIN device_shares s ON s.device_id = d.id
WHERE s.recipient_id = $1
ORDER BY last_seen_at DESC`
	rows, err := p.db.Query(q, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Device
	for rows.Next() {
		var d Device
		var accessPolicy []byte
		if err := rows.Scan(&d.ID, &d.UserID, &d.WorkerID, &d.Name, &d.Kind, &d.WorkerType, &d.RemoteAccess, &d.ConfigMode, &d.DefaultModel, &d.ApprovalMode, &d.Form, &d.Platform, &d.Version, &d.LastSeenAt, &d.CreatedAt, &d.InheritModels, &d.InheritMCP, &d.InheritSkills, &d.InheritAccess, &accessPolicy, &d.IsShared); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(accessPolicy, &d.AccessPolicy)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (p *Postgres) SetDeviceRemoteAccess(id, userID string, enabled bool) error {
	res, err := p.db.Exec(`UPDATE devices SET remote_access=$3, inherit_access=FALSE, access_policy=jsonb_build_object('desktop', TRUE, 'web', $3, 'mobile', $3) WHERE id=$1 AND user_id=$2 AND worker_type='personal-computer'`, id, userID, enabled)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) SetDeviceAccessPolicy(id, userID string, inherit bool, policy DeviceAccessPolicy) error {
	encoded, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	res, err := p.db.Exec(`UPDATE devices SET inherit_access=$3, access_policy=$4::jsonb, remote_access=($5 OR $6) WHERE id=$1 AND user_id=$2`, id, userID, inherit, encoded, policy.Web, policy.Mobile)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) GetAccountDeviceAccess(userID string) (AccountDeviceAccess, error) {
	access := DefaultAccountDeviceAccess()
	var encoded []byte
	err := p.db.QueryRow(`SELECT device_access FROM account_agent_settings WHERE user_id=$1`, userID).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return access, nil
	}
	if err != nil {
		return AccountDeviceAccess{}, err
	}
	if err := json.Unmarshal(encoded, &access); err != nil {
		return AccountDeviceAccess{}, err
	}
	return access, nil
}

func (p *Postgres) SetAccountDeviceAccess(userID string, access AccountDeviceAccess) error {
	if userID == "" {
		return errors.New("user id is required")
	}
	encoded, err := json.Marshal(access)
	if err != nil {
		return err
	}
	_, err = p.db.Exec(`INSERT INTO account_agent_settings (user_id, device_access, updated_at) VALUES ($1, $2::jsonb, now()) ON CONFLICT (user_id) DO UPDATE SET device_access=EXCLUDED.device_access, updated_at=now()`, userID, encoded)
	return err
}

func (p *Postgres) SetDeviceConfigMode(id, userID, mode string) error {
	if mode != "shared" && mode != "device" {
		return errors.New("invalid config mode")
	}
	inherits := mode == "shared"
	res, err := p.db.Exec(`UPDATE devices SET config_mode=$3, inherit_models=$4, inherit_mcp=$4, inherit_skills=$4 WHERE id=$1 AND user_id=$2`, id, userID, mode, inherits)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) SetDeviceConfigInheritance(id, userID string, models, mcp, skills bool) error {
	mode := "device"
	if models && mcp && skills {
		mode = "shared"
	}
	res, err := p.db.Exec(`UPDATE devices SET config_mode=$3, inherit_models=$4, inherit_mcp=$5, inherit_skills=$6 WHERE id=$1 AND user_id=$2`, id, userID, mode, models, mcp, skills)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) SetDeviceDefaultModel(id, userID, model string) error {
	res, err := p.db.Exec(`UPDATE devices SET default_model=$3 WHERE id=$1 AND user_id=$2`, id, userID, model)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) SetDeviceApprovalMode(id, userID, mode string) error {
	res, err := p.db.Exec(`UPDATE devices SET approval_mode=$3 WHERE id=$1 AND user_id=$2`, id, userID, mode)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) GetAccountAgentConfig(userID string) (AccountAgentConfig, error) {
	cfg := emptyAccountAgentConfig()
	err := p.db.QueryRow(`SELECT model, approval_mode, models, mcp, skills FROM account_agent_settings WHERE user_id=$1`, userID).Scan(&cfg.Model, &cfg.ApprovalMode, &cfg.Models, &cfg.MCP, &cfg.Skills)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return AccountAgentConfig{}, err
	}
	return cfg, nil
}

func (p *Postgres) SetAccountAgentConfig(userID string, cfg AccountAgentConfig) error {
	if userID == "" || !json.Valid(cfg.Models) || !json.Valid(cfg.MCP) || !json.Valid(cfg.Skills) {
		return errors.New("invalid account agent config")
	}
	if cfg.ApprovalMode == "" {
		cfg.ApprovalMode = "standard"
	}
	_, err := p.db.Exec(`INSERT INTO account_agent_settings (user_id, model, approval_mode, models, mcp, skills, updated_at)
VALUES ($1, $2, $3, $4::jsonb, $5::jsonb, $6::jsonb, now())
ON CONFLICT (user_id) DO UPDATE SET model=EXCLUDED.model, approval_mode=EXCLUDED.approval_mode, models=EXCLUDED.models, mcp=EXCLUDED.mcp, skills=EXCLUDED.skills, updated_at=now()`, userID, cfg.Model, cfg.ApprovalMode, []byte(cfg.Models), []byte(cfg.MCP), []byte(cfg.Skills))
	return err
}

func (p *Postgres) ShareDevice(id, ownerID, recipientID string) error {
	if ownerID == recipientID || recipientID == "" {
		return errors.New("recipient must be another user")
	}
	res, err := p.db.Exec(`
INSERT INTO device_shares (device_id, owner_id, recipient_id)
SELECT id, user_id, $3 FROM devices WHERE id = $1 AND user_id = $2
ON CONFLICT (device_id, recipient_id) DO NOTHING`, id, ownerID, recipientID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists bool
		if err := p.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM device_shares WHERE device_id=$1 AND recipient_id=$2)`, id, recipientID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

func (p *Postgres) UnshareDevice(id, ownerID, recipientID string) error {
	res, err := p.db.Exec(`DELETE FROM device_shares s USING devices d WHERE s.device_id=d.id AND d.id=$1 AND d.user_id=$2 AND s.recipient_id=$3`, id, ownerID, recipientID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) ListDeviceShares(id, ownerID string) ([]DeviceShare, error) {
	rows, err := p.db.Query(`
SELECT s.device_id, s.recipient_id, COALESCE(u.email,''), COALESCE(u.display_name,''), s.created_at
FROM device_shares s JOIN devices d ON d.id=s.device_id JOIN users u ON u.id=s.recipient_id
WHERE d.id=$1 AND d.user_id=$2 ORDER BY s.created_at`, id, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceShare
	for rows.Next() {
		var share DeviceShare
		if err := rows.Scan(&share.DeviceID, &share.UserID, &share.Email, &share.DisplayName, &share.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, share)
	}
	return out, rows.Err()
}

func (p *Postgres) RenameDevice(id, userID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("name required")
	}
	res, err := p.db.Exec(`UPDATE devices SET name = $1 WHERE id = $2 AND user_id = $3`, name, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) GetDevice(id, userID string) (Device, error) {
	const q = `
SELECT id, user_id, worker_id, name, kind, worker_type, remote_access, config_mode, default_model, approval_mode, form, platform, version, last_seen_at, created_at, inherit_models, inherit_mcp, inherit_skills, inherit_access, access_policy
FROM devices WHERE id = $1 AND user_id = $2`
	var d Device
	var accessPolicy []byte
	err := p.db.QueryRow(q, id, userID).
		Scan(&d.ID, &d.UserID, &d.WorkerID, &d.Name, &d.Kind, &d.WorkerType, &d.RemoteAccess, &d.ConfigMode, &d.DefaultModel, &d.ApprovalMode, &d.Form, &d.Platform, &d.Version, &d.LastSeenAt, &d.CreatedAt, &d.InheritModels, &d.InheritMCP, &d.InheritSkills, &d.InheritAccess, &accessPolicy)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	if err != nil {
		return Device{}, err
	}
	_ = json.Unmarshal(accessPolicy, &d.AccessPolicy)
	return d, nil
}

func (p *Postgres) DeleteDevice(id, userID string) error {
	res, err := p.db.Exec(`DELETE FROM devices WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

var _ = sql.ErrNoRows

// ---------- 配额 ----------

func (p *Postgres) GetQuota(userID string) (Quota, error) {
	q := DefaultQuota(userID)
	err := p.db.QueryRow(
		`SELECT max_devices, device_cpu, device_mem_mb, device_disk_gb FROM user_quotas WHERE user_id = $1`,
		userID,
	).Scan(&q.MaxDevices, &q.DeviceCPU, &q.DeviceMemMB, &q.DeviceDiskGB)
	if errors.Is(err, sql.ErrNoRows) {
		return q, nil
	}
	if err != nil {
		return q, err
	}
	return q, nil
}

func (p *Postgres) SetQuota(q Quota) error {
	if q.UserID == "" {
		return errors.New("userId required")
	}
	_, err := p.db.Exec(
		`INSERT INTO user_quotas (user_id, max_devices, device_cpu, device_mem_mb, device_disk_gb, updated_at)
		 VALUES ($1, $2, $3, $4, $5, now())
		 ON CONFLICT (user_id) DO UPDATE SET
		   max_devices = EXCLUDED.max_devices,
		   device_cpu = EXCLUDED.device_cpu,
		   device_mem_mb = EXCLUDED.device_mem_mb,
		   device_disk_gb = EXCLUDED.device_disk_gb,
		   updated_at = now()`,
		q.UserID, q.MaxDevices, q.DeviceCPU, q.DeviceMemMB, q.DeviceDiskGB,
	)
	return err
}

func (p *Postgres) ListAllDevices() ([]Device, error) {
	const q = `
	SELECT id, user_id, worker_id, name, kind, worker_type, remote_access, config_mode, default_model, approval_mode, form, platform, version, last_seen_at, created_at, inherit_models, inherit_mcp, inherit_skills, inherit_access, access_policy
FROM devices ORDER BY last_seen_at DESC LIMIT 500`
	rows, err := p.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var accessPolicy []byte
		if err := rows.Scan(&d.ID, &d.UserID, &d.WorkerID, &d.Name, &d.Kind, &d.WorkerType, &d.RemoteAccess, &d.ConfigMode, &d.DefaultModel, &d.ApprovalMode, &d.Form, &d.Platform, &d.Version, &d.LastSeenAt, &d.CreatedAt, &d.InheritModels, &d.InheritMCP, &d.InheritSkills, &d.InheritAccess, &accessPolicy); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(accessPolicy, &d.AccessPolicy)
		out = append(out, d)
	}
	return out, rows.Err()
}
