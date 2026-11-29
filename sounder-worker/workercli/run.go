// Package workercli provides the worker entry point shared by the standalone
// worker and the desktop application's built-in worker subprocess.
package workercli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getsounder/sounder-worker/internal/api"
	"github.com/getsounder/sounder-worker/internal/approval"
	"github.com/getsounder/sounder-worker/internal/buildinfo"
	"github.com/getsounder/sounder-worker/internal/protocol"
	"github.com/getsounder/sounder-worker/internal/session"
	"github.com/getsounder/sounder-worker/internal/sessionarchive"
	"github.com/getsounder/sounder-worker/internal/tunnel"
	"github.com/getsounder/sounder-worker/internal/webproxy"
)

func Run() {
	addr := flag.String("addr", "127.0.0.1:0", "监听地址；0 表示随机端口")
	proxyAddr := flag.String("proxy-addr", "127.0.0.1:0", "浏览器 HTTP 代理监听地址")
	data := flag.String("data", "/data", "数据目录（workspace / agent / sessions）")
	model := flag.String("model", "", "默认 provider/model")
	modelsFile := flag.String("models-file", os.Getenv("SOUNDER_MODELS_FILE"), "可选：PiG models.json（自定义 provider / 本地模型）")
	max := flag.Int("max", 4, "本 Worker 最大会话数")
	token := flag.String("token", "", "访问令牌；为空则随机生成")
	sysPrompt := flag.String("system-prompt", "", "默认 system prompt")
	meta := flag.String("meta-file", "", "可选：读取 {protocolVersion,pigVersion,pigCommit} 的 JSON")
	gateway := flag.String("gateway", "", "可选：ws(s)://gateway/v1/tunnel，启用反向隧道")
	gatewayToken := flag.String("gateway-token", "", "连接 Gateway 的 Bearer token")
	workerID := flag.String("worker-id", "", "Worker ID；默认取 hostname")
	workerKind := flag.String("worker-kind", "cloud", "desktop | cloud")
	controlPlane := flag.String("control-plane", "", "控制面地址；配合 -device-key 换取短期网关令牌")
	deviceKey := flag.String("device-key", "", "设备密钥（长期），用于定期换取短期网关令牌")
	archiveEnabled := flag.Bool("archive", true, "通过 Gateway 同步完整会话归档；单机演示可关闭并只使用在线 Worker 历史")
	flag.Parse()

	if *token == "" {
		*token = randomToken()
	}

	// 固定 PiG 的配置根，绝不读宿主 ~/.pig（否则多会话、多租户都会串）。
	if err := os.Setenv("PIG_HOME", *data); err != nil {
		log.Fatalf("set PIG_HOME: %v", err)
	}
	if err := os.MkdirAll(*data, 0o755); err != nil {
		log.Fatalf("mkdir data: %v", err)
	}
	workerIdentity := *workerID
	if workerIdentity == "" {
		workerIdentity, _ = os.Hostname()
		if workerIdentity == "" {
			workerIdentity = randomToken()[:12]
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var tokenMu sync.RWMutex
	gwToken := *gatewayToken
	setToken := func(t string) {
		tokenMu.Lock()
		gwToken = t
		tokenMu.Unlock()
	}
	getToken := func() string {
		tokenMu.RLock()
		defer tokenMu.RUnlock()
		return gwToken
	}
	if *deviceKey != "" && *controlPlane != "" {
		if tok, exp, err := refreshWorkerToken(ctx, *controlPlane, *deviceKey); err != nil {
			log.Printf("device key exchange failed: %v (fallback to configured token)", err)
		} else {
			setToken(tok)
			log.Printf("gateway token refreshed, expires %s", exp)
		}
		go func() {
			t := time.NewTicker(20 * time.Minute)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if tok, exp, err := refreshWorkerToken(ctx, *controlPlane, *deviceKey); err != nil {
						log.Printf("refresh gateway token: %v", err)
					} else {
						setToken(tok)
						log.Printf("gateway token refreshed, expires %s", exp)
					}
				}
			}
		}()
	}

	var archive *sessionarchive.Store
	var err error
	if *archiveEnabled {
		archive, err = sessionarchive.Open(*gateway, workerIdentity, *data, getToken)
		if err != nil {
			log.Fatalf("initialize Gateway session archive: %v", err)
		}
	}
	if archive != nil {
		restoreCtx, restoreCancel := context.WithTimeout(ctx, 2*time.Minute)
		var restored int
		for {
			restored, err = archive.Restore(restoreCtx)
			if err == nil {
				break
			}
			log.Printf("Gateway archive unavailable during startup; retrying restore: %v", err)
			select {
			case <-restoreCtx.Done():
				restoreCancel()
				log.Fatalf("restore session histories through Gateway: %v", err)
			case <-time.After(2 * time.Second):
			}
		}
		restoreCancel()
		if restored > 0 {
			log.Printf("restored %d session history file(s) through Gateway", restored)
		}
	}

	m := session.NewManager(*max, *data, *model, *sysPrompt)
	if archive != nil {
		m.SetHistoryArchive(func(id string) {
			syncCtx, syncCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer syncCancel()
			archive.LogSyncError(archive.SyncSession(syncCtx, id))
			archive.LogSyncError(archive.SyncLatestTurn(syncCtx, id))
		}, archive.DeleteSession)
	}
	if *modelsFile != "" {
		m.SetModelsFile(*modelsFile)
	}
	gate := approval.NewGate(5 * time.Minute)
	m.SetApprover(gate)

	if n := m.Restore(); n > 0 {
		log.Printf("restored %d session(s) from %s", n, *data)
	}
	if archive != nil {
		indexCtx, indexCancel := context.WithTimeout(ctx, 2*time.Minute)
		archive.LogSyncError(archive.SyncAll(indexCtx))
		indexCancel()
	}

	// Tie request contexts to process lifetime so persistent SSE and proxy
	// requests exit as soon as shutdown starts instead of holding Shutdown open.
	if archive != nil {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					syncCtx, syncCancel := context.WithTimeout(context.Background(), 2*time.Minute)
					archive.LogSyncError(archive.SyncAll(syncCtx))
					syncCancel()
				}
			}
		}()
	}

	info := loadMeta(*meta)
	srv := api.New(m, gate, info, *token)
	browserProxy := webproxy.New()
	srv.SetBrowserProxy(browserProxy)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	proxyLn, err := net.Listen("tcp", *proxyAddr)
	if err != nil {
		log.Fatalf("proxy listen: %v", err)
	}
	proxySrv := &http.Server{
		Handler:           browserProxy,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	if *gateway != "" {
		tc := tunnel.New(
			*gateway, getToken(), *token, workerIdentity, *workerKind, buildinfo.String(),
			"http://"+ln.Addr().String(), *max, m.Len,
		)
		tc.SetTokenFunc(getToken)
		m.SetEventSink(tc.Publish)
		go tc.Run(ctx)
		log.Printf("tunnel enabled: %s as %s (%s)", *gateway, workerIdentity, *workerKind)
	}

	go func() {
		// 启动器（桌面/控制面）靠这一行拿到端口与 token。
		fmt.Printf("READY {\"addr\":%q,\"token\":%q,\"proxyAddr\":%q,\"capacity\":%d}\n", ln.Addr().String(), *token, proxyLn.Addr().String(), *max)
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}()
	go func() {
		if err := proxySrv.Serve(proxyLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("browser proxy: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down: stop accepting, drain sessions")

	// 1. 停止接新请求
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	_ = proxySrv.Shutdown(shutdownCtx)

	// 2. 依次关闭会话（内部已保证 session -> runtime -> services）
	srv.CloseTerminals()
	m.CloseAll()
	if archive != nil {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		archive.LogSyncError(archive.SyncAll(syncCtx))
		syncCancel()
	}
	log.Println("bye")
}

func loadMeta(path string) protocol.Meta {
	m := protocol.Meta{
		ProtocolVersion: "v1",
		PigVersion:      os.Getenv("PIG_VERSION"),
		PigCommit:       os.Getenv("PIG_COMMIT"),
		Features:        []string{"sessions", "sse", "multi-session"},
	}
	if path == "" {
		return m
	}
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("read meta file: %v", err)
		return m
	}
	if err := json.Unmarshal(b, &m); err != nil {
		log.Printf("parse meta file: %v", err)
	}
	return m
}

func randomToken() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		log.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b[:])
}

// refreshWorkerToken 用设备密钥换一张短期网关令牌。
func refreshWorkerToken(ctx context.Context, server, deviceKey string) (string, time.Time, error) {
	body, _ := json.Marshal(map[string]any{})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(server, "/")+"/v1/worker-tokens/refresh", bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+deviceKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", time.Time{}, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", time.Time{}, err
	}
	exp, _ := time.Parse(time.RFC3339, out.ExpiresAt)
	return out.Token, exp, nil
}
