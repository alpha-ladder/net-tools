// Package login 调用 ops-api 的 LDAP 代理登录接口，拿到 session_id +
// 短期 JWT + WS 回传地址。
//
// HTTP 客户端：
//   - 强制 HTTPS
//   - 最低 TLS 由构建期 minTLS 注入
//   - 单次请求 10s 超时
//   - 不携带任何本地缓存（cookie/keyring 等），密码即用即弃
package login

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"net-tools/internal/meta"
	"net-tools/internal/version"
)

const (
	loginPath = "/api/v1/net-tools/login"
	timeout   = 10 * time.Second
)

// Request 是 POST /api/v1/net-tools/login 的请求体。
type Request struct {
	Username string          `json:"username"`
	Password string          `json:"password"`
	Client   meta.ClientInfo `json:"client"`
}

// Response 是 POST /api/v1/net-tools/login 的响应体。
type Response struct {
	SessionID      string    `json:"session_id"`
	Token          string    `json:"token"`
	ExpiresAt      time.Time `json:"expires_at"`
	MaxDurationSec int       `json:"max_duration_sec"`
	IdleTimeoutSec int       `json:"idle_timeout_sec"`
	StreamURL      string    `json:"stream_url"`
	// AvailableTools 由服务端按集群配置返回，登录后展示给用户。可选。
	AvailableTools []string `json:"available_tools,omitempty"`
}

// APIError 表示 ops-api 返回的业务错误。
type APIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("ops-api error %d: %s", e.Code, e.Message)
}

// Do 发送登录请求。caller 在调用前应清空 password 字符串，以减少 GC 前的
// 残留时长。
func Do(username, password string, info meta.ClientInfo) (*Response, error) {
	base, err := validateBase(version.OpsAPIURL)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(Request{
		Username: username,
		Password: password,
		Client:   info,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, base+loginPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "net-tools/"+version.Version)

	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: minTLSVersion()},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	if resp.StatusCode >= 400 {
		var apiErr APIError
		if jsonErr := json.Unmarshal(raw, &apiErr); jsonErr == nil && apiErr.Code != 0 {
			return nil, &apiErr
		}
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, string(raw))
	}

	var r Response
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	if r.SessionID == "" || r.Token == "" || r.StreamURL == "" {
		return nil, errors.New("invalid login response: missing session_id/token/stream_url")
	}
	return &r, nil
}

func validateBase(u string) (string, error) {
	u = strings.TrimRight(u, "/")
	if u == "" {
		return "", errors.New("opsAPIURL not injected at build time")
	}
	if !strings.HasPrefix(u, "https://") {
		return "", fmt.Errorf("opsAPIURL must be https, got %q", u)
	}
	return u, nil
}

func minTLSVersion() uint16 {
	switch version.MinTLS {
	case "1.3":
		return tls.VersionTLS13
	default:
		return tls.VersionTLS12
	}
}
