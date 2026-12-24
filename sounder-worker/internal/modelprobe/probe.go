package modelprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Request struct {
	Provider    string `json:"provider"`
	BaseURL     string `json:"baseUrl"`
	API         string `json:"api"`
	APIKey      string `json:"apiKey"`
	ClearAPIKey bool   `json:"clearApiKey"`
	Model       string `json:"model"`
}

type Model struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Run sends a bounded model-list or real inference request. PublicOnly confines
// server-side requests to public IPs; local workers can reach local providers.
func Run(ctx context.Context, req Request, operation string, publicOnly bool) ([]Model, error) {
	u, err := url.Parse(strings.TrimSpace(req.BaseURL))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("无效的 API 地址")
	}
	if publicOnly && u.Scheme != "https" {
		return nil, fmt.Errorf("账号配置测试只支持公网 HTTPS 地址")
	}
	if req.API != "openai-completions" && req.API != "openai-responses" && req.API != "anthropic-messages" {
		return nil, fmt.Errorf("此协议暂不支持获取或测试模型：%s", req.API)
	}
	if operation != "list" && operation != "test" {
		return nil, fmt.Errorf("invalid operation")
	}
	if operation == "test" && strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("请选择要测试的模型")
	}
	endpoint := "models"
	var payload any
	if operation == "test" {
		switch req.API {
		case "anthropic-messages":
			endpoint = "messages"
			payload = map[string]any{"model": req.Model, "max_tokens": 16, "messages": []any{map[string]string{"role": "user", "content": "Hi"}}}
		case "openai-responses":
			endpoint = "responses"
			payload = map[string]any{"model": req.Model, "max_output_tokens": 16, "input": "Hi"}
		default:
			endpoint = "chat/completions"
			payload = map[string]any{"model": req.Model, "max_tokens": 16, "messages": []any{map[string]string{"role": "user", "content": "Hi"}}}
		}
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + endpoint
	var body io.Reader
	method := http.MethodGet
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = bytes.NewReader(raw)
		method = http.MethodPost
	}
	r, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("无效的 API 地址")
	}
	r.Header.Set("Content-Type", "application/json")
	if req.API == "anthropic-messages" {
		r.Header.Set("anthropic-version", "2023-06-01")
		if req.APIKey != "" {
			r.Header.Set("x-api-key", req.APIKey)
		}
	} else if req.APIKey != "" {
		r.Header.Set("Authorization", "Bearer "+req.APIKey)
	}
	transport := &http.Transport{Proxy: nil}
	if publicOnly {
		dialer := &net.Dialer{Timeout: 8 * time.Second}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !ip.IP.IsGlobalUnicast() || ip.IP.IsPrivate() || ip.IP.IsLoopback() || ip.IP.IsLinkLocalUnicast() {
					return nil, fmt.Errorf("只允许访问公网地址")
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("无法解析地址")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		}
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(r)
	if err != nil {
		return nil, fmt.Errorf("连接服务商失败：%w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("读取服务商响应失败")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("服务商返回 HTTP %d", res.StatusCode)
	}
	if operation == "test" {
		var result map[string]any
		if json.Unmarshal(data, &result) != nil {
			return nil, fmt.Errorf("模型返回了无效响应")
		}
		if _, ok := result["error"]; ok {
			return nil, fmt.Errorf("模型返回错误")
		}
		field := "choices"
		if req.API == "openai-responses" {
			field = "output"
		}
		if req.API == "anthropic-messages" {
			field = "content"
		}
		if _, ok := result[field].([]any); !ok {
			return nil, fmt.Errorf("模型返回了无效的回复")
		}
		return nil, nil
	}
	var out struct {
		Data []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &out) != nil || out.Data == nil {
		return nil, fmt.Errorf("服务商返回了无效的模型列表")
	}
	models := make([]Model, 0, len(out.Data))
	for _, item := range out.Data {
		if item.ID != "" {
			name := item.Name
			if name == "" {
				name = item.DisplayName
			}
			models = append(models, Model{ID: item.ID, Name: name})
		}
	}
	return models, nil
}
