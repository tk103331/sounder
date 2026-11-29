// sounder-gateway：Worker 反向隧道的接入点与事件扇出层。
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/getsounder/sounder-gateway/internal/api"
	"github.com/getsounder/sounder-gateway/internal/archive"
	"github.com/getsounder/sounder-gateway/internal/buildinfo"
	"github.com/getsounder/sounder-gateway/internal/coord"
	"github.com/getsounder/sounder-gateway/internal/registry"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9090", "监听地址")
	token := flag.String("token", "", "管理访问令牌；为空则不校验")
	workerSecret := flag.String("worker-secret", "", "Worker 设备 token 的 HMAC 密钥（与服务端一致）；为空则不接受设备 token")
	stale := flag.Duration("stale", 90*time.Second, "心跳超时，超时后从注册表移除")
	redisAddr := flag.String("redis", env("REDIS_ADDR", "127.0.0.1:6379"), "Redis 地址")
	redisPassword := flag.String("redis-password", env("REDIS_PASSWORD", ""), "Redis 密码")
	dsn := flag.String("dsn", env("SOUNDER_DSN", "postgres://sounder:sounder@127.0.0.1:5432/sounder?sslmode=disable"), "Postgres DSN")
	singleNode := flag.Bool("single-node", false, "单机演示模式：使用进程内协调，不连接 Redis/Postgres")
	minioEndpoint := flag.String("minio-endpoint", env("MINIO_ENDPOINT", ""), "会话归档 MinIO endpoint")
	minioAccessKey := flag.String("minio-access-key", env("MINIO_ROOT_USER", ""), "MinIO access key")
	minioSecretKey := flag.String("minio-secret-key", env("MINIO_ROOT_PASSWORD", ""), "MinIO secret key")
	minioBucket := flag.String("minio-bucket", env("MINIO_BUCKET", "sounder"), "MinIO session archive bucket")
	nodeID := flag.String("node-id", env("GATEWAY_ID", ""), "Gateway 实例 ID；默认使用 hostname")
	flag.Parse()

	reg := registry.New()
	node := *nodeID
	if node == "" {
		node, _ = os.Hostname()
	}
	if node == "" {
		log.Fatal("gateway node ID is empty")
	}
	var coordinator api.Coordination
	var persistentCoordinator *coord.Coordinator
	var err error
	if *singleNode {
		coordinator = coord.NewSingleNode(node, reg)
	} else {
		openCtx, openCancel := context.WithTimeout(context.Background(), 15*time.Second)
		persistentCoordinator, err = coord.Open(openCtx, *redisAddr, *redisPassword, *dsn, node, reg)
		openCancel()
		if err != nil {
			log.Fatalf("initialize shared coordination: %v", err)
		}
		coordinator = persistentCoordinator
		defer persistentCoordinator.Close()
	}
	archiveCtx, archiveCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	archiveStore, err := archive.Open(archiveCtx, *minioEndpoint, *minioAccessKey, *minioSecretKey, *minioBucket)
	archiveCancel()
	if err != nil {
		log.Fatalf("initialize MinIO session archive: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if persistentCoordinator != nil {
		go persistentCoordinator.RunRPC(ctx)
		go func() {
			t := time.NewTicker(15 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					refreshCtx, refreshCancel := context.WithTimeout(ctx, 5*time.Second)
					persistentCoordinator.Refresh(refreshCtx, reg.List())
					persistentCoordinator.MarkExpired(refreshCtx)
					refreshCancel()
					for _, id := range reg.Cleanup(*stale) {
						log.Printf("worker evicted (stale): %s", id)
						cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 5*time.Second)
						coordinator.MarkUnregistered(cleanupCtx, id)
						cleanupCancel()
					}
				}
			}
		}()
	}

	srv := api.New(reg, coordinator, *token, *workerSecret)
	srv.SetArchiveStore(archiveStore)
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("sounder-gateway %s node=%s listening on %s", buildinfo.String(), node, ln.Addr())
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}()

	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdown)
	log.Println("bye")
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
