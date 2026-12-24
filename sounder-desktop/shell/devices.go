package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Device 是本机的一个 Worker 运行环境（一个容器 / 一个进程）。
// 每个设备有独立的数据目录，因此会话、历史互不干扰。
type Device struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	WorkerType   string    `json:"workerType"`           // local-computer | local-sandbox
	ConfigMode   string    `json:"configMode,omitempty"` // shared | device
	ShareEnabled bool      `json:"shareEnabled,omitempty"`
	Kind         string    `json:"kind"` // desktop-container | desktop-process
	Platform     string    `json:"platform"`
	Form         string    `json:"form"` // computer（提交镜像）| sandbox（挂载目录）
	Container    string    `json:"container,omitempty"`
	DataDir      string    `json:"dataDir"`
	CreatedAt    time.Time `json:"createdAt"`

	// 运行时字段（不落盘）
	Status  string `json:"status"` // running | stopped
	BaseURL string `json:"baseUrl,omitempty"`
	Token   string `json:"token,omitempty"`
	Active  bool   `json:"active,omitempty"`
}

type deviceRuntime struct {
	Device
	runner              Runner
	remoteDesktopURL    string
	remoteDesktopServer *http.Server

	// 控制面登录后下发的隧道参数（优先于启动参数）
	tunnelGateway      string
	tunnelToken        string
	tunnelControlPlane string
	tunnelDeviceKey    string
}

type devicesFile struct {
	Devices []Device `json:"devices"`
}

func newDeviceID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("dev_%d", time.Now().UnixNano()%1e8)
	}
	return "dev_" + hex.EncodeToString(b[:])
}

func (s *Service) devicesPath() string {
	return filepath.Join(s.cfg.DataDir, "devices.json")
}

// loadDevices 读取落盘的设备列表；首次运行会迁移旧的单容器数据目录。
func (s *Service) loadDevices() error {
	if s.loaded {
		return nil
	}
	s.devices = make(map[string]*deviceRuntime)
	s.order = nil
	migrated := false

	raw, err := os.ReadFile(s.devicesPath())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		var f devicesFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return fmt.Errorf("read devices: %w", err)
		} else {
			for _, d := range f.Devices {
				dc := d
				// Execution kind, never list position, determines the device type.
				workerType, platform := "local-sandbox", "linux"
				if dc.Kind == "desktop-process" {
					workerType, platform = "local-computer", runtime.GOOS
				}
				if dc.WorkerType != workerType || dc.Platform != platform {
					migrated = true
					if dc.WorkerType == "local-computer" && workerType == "local-sandbox" {
						dc.ShareEnabled = false
						if dc.Name == "本机设备" || dc.Name == "本地电脑" {
							dc.Name = "本地沙箱（原本机设备）"
						}
					}
					dc.WorkerType, dc.Platform = workerType, platform
				}
				if dc.Status == "" {
					dc.Status = "stopped"
				}
				if dc.Form == "" {
					dc.Form = "sandbox"
				}
				s.devices[dc.ID] = &deviceRuntime{Device: dc}
				s.order = append(s.order, dc.ID)
			}
		}
	}

	// 旧版本只有一个 DataDir 作为 /data，这里把它当成默认设备，避免会话“消失”。
	if _, err := os.Stat(filepath.Join(s.cfg.DataDir, "sessions")); len(s.devices) == 0 && err == nil {
		id := newDeviceID()
		def := Device{
			ID:         id,
			Name:       "本地沙箱（原本机设备）",
			WorkerType: "local-sandbox",
			Kind:       "desktop-container",
			Platform:   "linux",
			Form:       "sandbox",
			Container:  s.containerName(id),
			DataDir:    s.cfg.DataDir,
			CreatedAt:  time.Now(),
			Status:     "stopped",
		}
		s.devices[id] = &deviceRuntime{Device: def}
		s.order = append(s.order, id)
		migrated = true
	}
	hasComputer := false
	for _, d := range s.devices {
		hasComputer = hasComputer || d.WorkerType == "local-computer"
	}
	if !hasComputer {
		id := newDeviceID()
		dataDir := filepath.Join(s.cfg.DataDir, "devices", id)
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return err
		}
		// Reuse provider configuration, while keeping Linux session history separate.
		if models, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "models.json")); err == nil {
			if err := os.WriteFile(filepath.Join(dataDir, "models.json"), models, 0o600); err != nil {
				return err
			}
		}
		s.devices[id] = &deviceRuntime{Device: Device{
			ID: id, Name: "本地电脑", WorkerType: "local-computer",
			Kind: "desktop-process", Platform: runtime.GOOS, Form: "computer",
			DataDir: dataDir, CreatedAt: time.Now(), Status: "stopped",
		}}
		s.order = append([]string{id}, s.order...)
		migrated = true
	}
	if migrated {
		if err := s.saveDevicesLocked(); err != nil {
			return err
		}
	}

	for _, id := range s.order {
		d := s.devices[id]
		if d.Kind == "desktop-container" && d.Container != "" {
			if containerRunning(d.Container) {
				d.Status = "running"
				if ep, ok := s.containerEndpoint(d.Container); ok {
					d.BaseURL = ep
				}
			}
		}
	}
	s.loaded = true
	return nil
}

func (s *Service) saveDevicesLocked() error {
	if err := os.MkdirAll(s.cfg.DataDir, 0o755); err != nil {
		return err
	}
	f := devicesFile{Devices: make([]Device, 0, len(s.order))}
	for _, id := range s.order {
		d := s.devices[id].Device
		// 运行时字段不落盘
		d.Status = ""
		d.BaseURL = ""
		d.Token = ""
		d.Active = false
		f.Devices = append(f.Devices, d)
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.devicesPath(), b, 0o644)
}

// CanCreateLocalSandbox reports whether the local Docker daemon is available.
func (s *Service) CanCreateLocalSandbox() bool {
	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").Run() == nil
}

func (s *Service) containerName(id string) string {
	return "sounder-desktop-" + strings.TrimPrefix(id, "dev_")
}

// ListDevices 返回本机设备（含运行状态）；不含 token。
func (s *Service) ListDevices() ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return nil, err
	}
	out := make([]Device, 0, len(s.order))
	for _, id := range s.order {
		d := s.devices[id]
		dev := d.Device
		if d.runner != nil {
			dev.Status = "running"
		} else if dev.Status == "" {
			dev.Status = "stopped"
		}
		if dev.Kind == "desktop-container" && dev.Container != "" && containerRunning(dev.Container) {
			dev.Status = "running"
		}
		dev.Active = id == s.active
		dev.Token = ""
		dev.BaseURL = ""
		out = append(out, dev)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].WorkerType == "local-computer") != (out[j].WorkerType == "local-computer") {
			return out[i].WorkerType == "local-computer"
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// AddDevice 新建一个本机设备（容器/进程），并立即启动。
func (s *Service) AddDevice(name string) (Device, error) {
	return s.AddDeviceWithForm(name, "sandbox")
}

// SetDeviceShareEnabled toggles registration of the local computer for Web/mobile access.
func (s *Service) SetDeviceShareEnabled(id string, enabled bool) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return Device{}, err
	}
	d, ok := s.devices[id]
	if !ok {
		return Device{}, fmt.Errorf("device not found")
	}
	if d.WorkerType != "local-computer" {
		return Device{}, fmt.Errorf("only the local computer can be shared")
	}
	previous := d.ShareEnabled
	d.ShareEnabled = enabled
	if err := s.saveDevicesLocked(); err != nil {
		d.ShareEnabled = previous
		return Device{}, err
	}
	return d.Device, nil
}

// AddDeviceWithForm 新建一台设备；form=computer 时关机走镜像提交。
func (s *Service) AddDeviceWithForm(name, form string) (Device, error) {
	return s.AddDeviceWithConfig(name, form, "shared")
}

// AddDeviceWithConfig 新建设备，并选择继承系统配置或使用独立配置。
func (s *Service) AddDeviceWithConfig(name, form, configMode string) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return Device{}, err
	}

	id := newDeviceID()
	name = strings.TrimSpace(name)
	if name == "" {
		name = fmt.Sprintf("本机设备 %d", len(s.order)+1)
	}
	if form != "computer" {
		form = "sandbox"
	}
	if configMode != "device" {
		configMode = "shared"
	}
	dev := Device{
		ID:         id,
		Name:       name,
		WorkerType: "local-sandbox",
		Kind:       "desktop-container",
		Platform:   "linux",
		Form:       form,
		ConfigMode: configMode,
		Container:  s.containerName(id),
		DataDir:    filepath.Join(s.cfg.DataDir, "devices", id),
		CreatedAt:  time.Now(),
		Status:     "stopped",
	}
	d := &deviceRuntime{Device: dev}
	s.devices[id] = d
	s.order = append(s.order, id)
	if err := s.saveDevicesLocked(); err != nil {
		return Device{}, err
	}

	started, err := s.startDeviceLocked(d)
	if err != nil {
		// 起不来就把这条登记删掉，避免列表里留一个坏设备。
		delete(s.devices, id)
		s.order = removeString(s.order, id)
		_ = s.saveDevicesLocked()
		return Device{}, err
	}
	return started, nil
}

// StartDevice 启动指定设备；已经运行时直接返回其地址。
func (s *Service) StartDevice(id string) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return Device{}, err
	}
	d, ok := s.devices[id]
	if !ok {
		return Device{}, fmt.Errorf("device not found")
	}
	return s.startDeviceLocked(d)
}

func (s *Service) startDeviceLocked(d *deviceRuntime) (Device, error) {
	if d.runner != nil && d.BaseURL != "" {
		d.Status = "running"
		return d.Device, nil
	}

	// computer 形态：容器还在就原地启动，不重建（状态在容器/提交的镜像里）。
	if d.Kind == "desktop-container" && d.Form == "computer" && containerExists(d.Container) {
		if !containerRunning(d.Container) {
			if out, err := exec.Command("docker", "start", d.Container).CombinedOutput(); err != nil {
				return Device{}, fmt.Errorf("docker start: %v: %s", err, strings.TrimSpace(string(out)))
			}
		}
		base, ok := s.containerEndpoint(d.Container)
		if !ok {
			return Device{}, fmt.Errorf("容器已启动但没有端口映射")
		}
		token := containerToken(d.Container)
		ep := Endpoint{BaseURL: base, Token: token, Mode: "container", DeviceID: d.ID}
		if err := waitHealthy(context.Background(), ep); err != nil {
			return Device{}, err
		}
		// 用一个只负责停止的 runner 占位，避免下次又当新设备处理。
		d.runner = &ContainerRunner{Container: d.Container, NoBind: true}
		d.BaseURL = base
		d.Token = token
		d.Status = "running"
		s.active = d.ID
		s.ep = ep
		go s.registerDevice(d.Device)
		return d.Device, nil
	}
	if err := os.MkdirAll(d.DataDir, 0o755); err != nil {
		return Device{}, err
	}
	extra := s.workerExtraArgs(d)

	var runner Runner
	if d.Kind == "desktop-process" {
		runner = &ProcessRunner{Binary: s.cfg.Binary, DataDir: d.DataDir, Model: s.cfg.Model, Extra: extra}
	} else {
		image := s.cfg.Image
		noBind := false
		if d.Form == "computer" {
			// 有提交过的镜像就用它，状态原地恢复。
			if committed := committedDeviceImage(d.ID); imageExists(committed) {
				image = committed
			}
			noBind = true
		}
		runner = &ContainerRunner{
			Image:     image,
			Container: d.Container,
			DataDir:   d.DataDir,
			Model:     s.cfg.Model,
			Extra:     extra,
			NoBind:    noBind,
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	ep, err := runner.Start(ctx, s.workspace)
	if err != nil {
		return Device{}, err
	}
	d.runner = runner
	d.BaseURL = ep.BaseURL
	d.Token = ep.Token
	d.Status = "running"
	s.active = d.ID
	s.ep = ep
	s.ep.DeviceID = d.ID

	// 登记到控制面；失败不影响本地使用，只是别的端暂时看不到这台设备。
	go s.registerDevice(d.Device)
	return d.Device, nil
}

// StopDevice 停止设备但保留数据目录，下次启动还是同一台设备。
func (s *Service) StopDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return fmt.Errorf("device not found")
	}
	if d.WorkerType == "local-computer" {
		return fmt.Errorf("the local computer cannot be shut down from Sounder")
	}
	_ = stopRemoteDesktop(d)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var err error
	if d.Kind == "desktop-container" && d.Form == "computer" {
		// 关机前先把容器提交成镜像，再停机（容器保留）。
		img := committedDeviceImage(id)
		if out, cerr := exec.CommandContext(ctx, "docker", "commit", d.Container, img).CombinedOutput(); cerr != nil {
			log.Printf("commit %s failed: %v: %s", d.Container, cerr, strings.TrimSpace(string(out)))
		}
		if out, serr := exec.CommandContext(ctx, "docker", "stop", d.Container).CombinedOutput(); serr != nil && containerRunning(d.Container) {
			log.Printf("stop %s failed: %v: %s", d.Container, serr, strings.TrimSpace(string(out)))
		}
	} else if d.runner != nil {
		err = d.runner.Stop(ctx)
	}
	d.runner = nil
	d.Status = "stopped"
	d.BaseURL = ""
	d.Token = ""
	if s.active == id {
		s.ep = Endpoint{}
	}
	return err
}

// RemoveDevice 停止并删除设备（连同它的数据目录）。
func (s *Service) RemoveDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return err
	}
	d, ok := s.devices[id]
	if !ok {
		return fmt.Errorf("device not found")
	}
	if d.WorkerType == "local-computer" {
		return fmt.Errorf("the local computer cannot be removed")
	}
	if len(s.devices) <= 1 {
		return fmt.Errorf("至少保留一个设备")
	}
	_ = stopRemoteDesktop(d)
	if d.runner != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = d.runner.Stop(ctx)
		cancel()
	}
	// 默认设备的数据目录就是 DataDir 根，不能整目录删掉。
	if filepath.Clean(d.DataDir) != filepath.Clean(s.cfg.DataDir) {
		_ = os.RemoveAll(d.DataDir)
	}
	delete(s.devices, id)
	s.order = removeString(s.order, id)
	if s.active == id {
		s.active = ""
		s.ep = Endpoint{}
	}
	return s.saveDevicesLocked()
}

// RemoteDesktop 返回嵌入式桌面页面地址。
type RemoteDesktop struct {
	URL string `json:"url"`
}

// OpenRemoteDesktop 启动当前设备的 KasmVNC 桌面并返回本机反代地址。
// 目前只支持本地 Docker 容器设备；云端设备需要媒体隧道后再接入。
func (s *Service) OpenRemoteDesktop(id string) (RemoteDesktop, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return RemoteDesktop{}, err
	}
	d, ok := s.devices[id]
	if !ok {
		return RemoteDesktop{}, fmt.Errorf("device not found")
	}
	if d.Kind != "desktop-container" {
		return RemoteDesktop{}, fmt.Errorf("远程桌面目前只支持容器设备")
	}
	if d.runner == nil {
		return RemoteDesktop{}, fmt.Errorf("请先启动设备")
	}
	if d.remoteDesktopURL == "" {
		portOut, err := exec.Command("docker", "port", d.Container, "6901/tcp").Output()
		if err != nil {
			return RemoteDesktop{}, fmt.Errorf("读取 Worker KasmVNC 端口失败: %w", err)
		}
		addr := strings.TrimSpace(strings.Split(string(portOut), "\n")[0])
		idx := strings.LastIndex(addr, ":")
		if idx < 0 {
			return RemoteDesktop{}, fmt.Errorf("Worker KasmVNC 返回了无效端口: %q", addr)
		}
		upstream, err := url.Parse("https://127.0.0.1:" + addr[idx+1:])
		if err != nil {
			return RemoteDesktop{}, err
		}
		proxy := httputil.NewSingleHostReverseProxy(upstream)
		// The upstream is the random port Docker bound to loopback for this container.
		// KasmVNC creates a per-container self-signed certificate, so TLS is terminated
		// locally here and the browser only connects to this loopback listener.
		proxy.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
		credentials := base64.StdEncoding.EncodeToString([]byte("kasm_user:sounder-worker-desktop"))
		director := proxy.Director
		proxy.Director = func(r *http.Request) {
			director(r)
			r.Header.Set("Authorization", "Basic "+credentials)
		}
		proxy.ModifyResponse = func(resp *http.Response) error {
			resp.Header.Del("X-Frame-Options")
			return nil
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return RemoteDesktop{}, err
		}
		d.remoteDesktopServer = &http.Server{Handler: proxy}
		go func() { _ = d.remoteDesktopServer.Serve(listener) }()
		d.remoteDesktopURL = "http://" + listener.Addr().String()
	}

	return RemoteDesktop{URL: d.remoteDesktopURL}, nil
}

// NavigateRemoteBrowser opens a URL in Chromium inside the Kasm desktop and
// routes its HTTP(S) traffic through the selected Worker container's proxy.
func (s *Service) NavigateRemoteBrowser(id, rawURL string) error {
	target, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") || target.User != nil {
		return fmt.Errorf("请输入有效的 http 或 https 地址")
	}
	s.mu.Lock()
	d, ok := s.devices[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("device not found")
	}
	if d.Kind != "desktop-container" || d.runner == nil {
		s.mu.Unlock()
		return fmt.Errorf("浏览器代理目前需要运行中的本机容器设备")
	}
	workerContainer := d.Container
	workerBase, workerToken := d.BaseURL, d.Token
	s.mu.Unlock()

	inspect, err := exec.Command("docker", "inspect", "--format", "{{.NetworkSettings.Networks.bridge.IPAddress}}", workerContainer).Output()
	if err != nil {
		return fmt.Errorf("读取 Worker 网络地址失败: %w", err)
	}
	workerIP := strings.TrimSpace(string(inspect))
	if workerIP == "" {
		return fmt.Errorf("Worker 没有容器网络地址")
	}
	clientIP := workerIP
	body, _ := json.Marshal(map[string]string{"ip": clientIP})
	request, err := http.NewRequest(http.MethodPut, strings.TrimRight(workerBase, "/")+"/v1/browser-proxy/clients", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+workerToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("向 Worker 登记浏览器代理客户端失败: %w", err)
	}
	responseBody, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("Worker 拒绝浏览器代理客户端: %s", strings.TrimSpace(string(responseBody)))
	}
	proxyURL := "http://" + net.JoinHostPort(workerIP, "3128")
	args := []string{
		"exec", "-d", "-u", "kasm-user", "-e", "DISPLAY=:1", "-e", "HOME=/home/kasm-user", workerContainer,
		"google-chrome", "--no-sandbox", "--disable-dev-shm-usage", "--proxy-server=" + proxyURL,
		"--user-data-dir=/home/kasm-user/.config/sounder-browser", "--new-window", target.String(),
	}
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("启动 Worker 代理浏览器失败: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func stopRemoteDesktop(d *deviceRuntime) error {
	if d.remoteDesktopServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = d.remoteDesktopServer.Shutdown(ctx)
		cancel()
		d.remoteDesktopServer = nil
	}
	if d.remoteDesktopURL == "" || d.Container == "" {
		return nil
	}
	d.remoteDesktopURL = ""
	return nil
}

// SetDeviceTunnel 用控制面下发的设备 token 重新拉起设备，
// 让隧道凭据从"共享管理 token"换成"这台设备专属的 token"。
func (s *Service) SetDeviceTunnel(id, gateway, token string) (Device, error) {
	return s.SetDeviceTunnelWithKey(id, gateway, token, "", "")
}

// SetDeviceTunnelWithKey 进一步支持"设备密钥 + 控制面"模式：
// Worker 自己用长期密钥换短期网关令牌，容器启动参数里不再放长期凭据。
func (s *Service) SetDeviceTunnelWithKey(id, gateway, token, controlPlane, deviceKey string) (Device, error) {
	s.mu.Lock()
	if err := s.loadDevices(); err != nil {
		s.mu.Unlock()
		return Device{}, err
	}
	d, ok := s.devices[id]
	if !ok {
		s.mu.Unlock()
		return Device{}, fmt.Errorf("device not found")
	}
	changed := d.tunnelGateway != gateway || d.tunnelToken != token ||
		d.tunnelControlPlane != controlPlane || d.tunnelDeviceKey != deviceKey
	d.tunnelGateway = gateway
	d.tunnelToken = token
	d.tunnelControlPlane = controlPlane
	d.tunnelDeviceKey = deviceKey
	if !changed && d.runner != nil {
		dev := d.Device
		s.mu.Unlock()
		return dev, nil
	}
	// 需要重连隧道：先停掉再按新参数启动。
	active, endpoint := s.active, s.ep
	if d.runner != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = d.runner.Stop(ctx)
		cancel()
		d.runner = nil
		d.BaseURL = ""
		d.Token = ""
	}
	dev, err := s.startDeviceLocked(d)
	// 后台登记其它沙箱时，不应改变客户端当前选择的执行设备。
	if active != d.ID {
		s.active, s.ep = active, endpoint
	}
	s.mu.Unlock()
	return dev, err
}

// RenameDevice 修改设备显示名。
func (s *Service) RenameDevice(id, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadDevices(); err != nil {
		return err
	}
	d, ok := s.devices[id]
	if !ok {
		return fmt.Errorf("device not found")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("name required")
	}
	d.Name = name
	return s.saveDevicesLocked()
}

func removeString(list []string, v string) []string {
	out := list[:0]
	for _, item := range list {
		if item != v {
			out = append(out, item)
		}
	}
	return out
}

func containerRunning(name string) bool {
	out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", name).Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

func (s *Service) containerEndpoint(name string) (string, bool) {
	out, err := exec.Command("docker", "port", name, "8080/tcp").Output()
	if err != nil {
		return "", false
	}
	addr := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		return "", false
	}
	return "http://127.0.0.1:" + addr[idx+1:], true
}

// workerExtraArgs 给 Worker 加上反向隧道与设备身份参数，让它对控制面可见。
func (s *Service) workerExtraArgs(d *deviceRuntime) []string {
	if s.cfg.Gateway == "" && d.tunnelGateway == "" {
		return nil
	}
	gw := s.cfg.Gateway
	if d.tunnelGateway != "" {
		gw = d.tunnelGateway
	}
	// 容器里的 127.0.0.1 是容器自己；桌面容器要访问宿主机上的网关。
	if d.Kind != "desktop-process" {
		gw = strings.ReplaceAll(gw, "127.0.0.1", "host.docker.internal")
		gw = strings.ReplaceAll(gw, "localhost", "host.docker.internal")
	}
	kind := "desktop"
	args := []string{"-gateway=" + gw, "-worker-id=" + d.ID, "-worker-kind=" + kind}
	if d.tunnelDeviceKey != "" && d.tunnelControlPlane != "" {
		cp := d.tunnelControlPlane
		if d.Kind != "desktop-process" {
			cp = strings.ReplaceAll(cp, "127.0.0.1", "host.docker.internal")
			cp = strings.ReplaceAll(cp, "localhost", "host.docker.internal")
		}
		args = append(args, "-control-plane="+cp, "-device-key="+d.tunnelDeviceKey)
	} else {
		token := s.cfg.GatewayToken
		if d.tunnelToken != "" {
			token = d.tunnelToken
		}
		if token != "" {
			args = append(args, "-gateway-token="+token)
		}
	}
	return args
}

// registerDevice 把本机设备登记到控制面（需要 -server 与访问 token）。
func (s *Service) registerDevice(d Device) {
	server := strings.TrimRight(s.cfg.Server, "/")
	if server == "" || s.cfg.AccessToken == "" {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"kind":         d.Kind,
		"workerId":     d.ID,
		"name":         d.Name,
		"platform":     d.Platform,
		"workerType":   d.WorkerType,
		"configMode":   d.ConfigMode,
		"remoteAccess": d.ShareEnabled,
		"version":      "0.1.0",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/v1/devices", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.AccessToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		fmt.Printf("register device %s failed: %s %s\n", d.ID, resp.Status, strings.TrimSpace(string(b)))
	}
}

// committedDeviceImage 是 computer 形态设备的提交镜像。
func committedDeviceImage(id string) string {
	return "sounder-device-" + strings.TrimPrefix(id, "dev_") + ":latest"
}

func containerExists(name string) bool {
	if name == "" {
		return false
	}
	return exec.Command("docker", "inspect", "-f", "{{.Id}}", name).Run() == nil
}

// containerToken 从已存在容器的启动参数里取回 worker token（computer 原地启动要复用）。
func containerToken(name string) string {
	out, err := exec.Command("docker", "inspect", "-f", `{{join .Config.Cmd " "}}`, name).Output()
	if err != nil {
		return ""
	}
	for _, f := range strings.Fields(string(out)) {
		if strings.HasPrefix(f, "-token=") {
			return strings.TrimPrefix(f, "-token=")
		}
	}
	return ""
}

func imageExists(tag string) bool {
	return exec.Command("docker", "image", "inspect", tag).Run() == nil
}
