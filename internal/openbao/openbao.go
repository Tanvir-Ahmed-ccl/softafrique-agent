// Package openbao is a small OpenBao (Vault-compatible) KV v2 client used to
// escrow and recover a device's restic encryption key.
//
// Only the operations the agent needs are implemented: KV v2 read and write,
// with either a pre-issued token or AppRole login. Nothing here can list,
// delete or rotate secrets, so a compromised agent cannot enumerate the vault
// or destroy another device's escrow entry.
package openbao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

// ErrNotFound means the requested secret does not exist in the KV mount.
var ErrNotFound = errors.New("secret not found in OpenBao")

const (
	// DefaultMount is the KV v2 mount path used when Config.Mount is empty.
	DefaultMount = "secret"
	// DefaultPathPrefix is the prefix under the mount for device escrow entries.
	DefaultPathPrefix = "softafrique/backup-agent/devices"
	// DefaultAuthMount is the AppRole auth mount path.
	DefaultAuthMount = "approle"
	defaultTimeout   = 30 * time.Second
	maxBodyBytes     = 1 << 20
)

// Config describes an OpenBao connection. Exactly one authentication method
// must be set: a token, or an AppRole role id plus secret id.
type Config struct {
	// Address is the OpenBao base URL, e.g. https://openbao.softafrique.net.
	Address string

	// Mount is the KV v2 mount path. Defaults to "secret".
	Mount string

	// PathPrefix is the path under the mount that holds one entry per device.
	// Defaults to DefaultPathPrefix.
	PathPrefix string

	// Namespace is sent as the X-Vault-Namespace header. Optional.
	Namespace string

	// Token is a pre-issued token. It is held in memory and never logged.
	Token string

	// RoleID and SecretID authenticate through AppRole. SecretID is treated as
	// a secret and is never logged.
	RoleID   string
	SecretID string

	// AuthMount is the AppRole auth mount path. Defaults to "approle".
	AuthMount string

	// CACertFile optionally replaces the system trust store with this PEM file.
	CACertFile string

	// Timeout bounds each HTTP request. Defaults to 30 seconds.
	Timeout time.Duration
}

// Entry is the escrowed material for one device. Only EncryptionKey is secret;
// the rest is non-secret context recorded alongside it.
type Entry struct {
	DeviceID      string `json:"device_id"`
	EncryptionKey string `json:"encryption_key"`
	Tenant        string `json:"tenant,omitempty"`
	Repository    string `json:"repository,omitempty"`
	BackupPath    string `json:"backup_path,omitempty"`
	AgentVersion  string `json:"agent_version,omitempty"`
	EscrowedAt    string `json:"escrowed_at,omitempty"`
}

// Client is safe for concurrent use. It logs in lazily and caches the token.
type Client struct {
	cfg  Config
	http *http.Client
	base *url.URL

	mu    sync.Mutex
	token string
}

// New validates cfg and returns a client. It does not contact the server.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Address) == "" {
		return nil, errors.New("openbao: address is required")
	}
	base, err := normalizeAddress(cfg.Address)
	if err != nil {
		return nil, err
	}
	if cfg.Mount == "" {
		cfg.Mount = DefaultMount
	}
	if cfg.PathPrefix == "" {
		cfg.PathPrefix = DefaultPathPrefix
	}
	if cfg.AuthMount == "" {
		cfg.AuthMount = DefaultAuthMount
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}

	hasToken := strings.TrimSpace(cfg.Token) != ""
	hasAppRole := strings.TrimSpace(cfg.RoleID) != "" || strings.TrimSpace(cfg.SecretID) != ""
	if hasToken && hasAppRole {
		return nil, errors.New("openbao: set either a token or AppRole credentials, not both")
	}
	if !hasToken && !hasAppRole {
		return nil, errors.New("openbao: a token or AppRole role_id/secret_id is required")
	}
	if hasAppRole && (strings.TrimSpace(cfg.RoleID) == "" || strings.TrimSpace(cfg.SecretID) == "") {
		return nil, errors.New("openbao: AppRole needs both role_id and secret_id")
	}

	tlsConfig, err := tlsConfigFor(cfg.CACertFile)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		TLSClientConfig: tlsConfig,
		Proxy:           http.ProxyFromEnvironment,
	}
	client := &http.Client{
		Timeout:   cfg.Timeout,
		Transport: transport,
		// OpenBao does not redirect KV or login calls. Refusing redirects keeps
		// the token from being replayed to another host if one ever appears.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Client{
		cfg:  cfg,
		http: client,
		base: base,
		// A pre-issued token is used as-is; AppRole logs in on first use.
		token: strings.TrimSpace(cfg.Token),
	}, nil
}

// Path returns the KV v2 path an entry is stored under. It is safe to log.
func (c *Client) Path(deviceID string) string {
	return path.Join(c.cfg.PathPrefix, deviceID)
}

// Put stores entry under Path(entry.DeviceID).
func (c *Client) Put(ctx context.Context, entry Entry) error {
	if strings.TrimSpace(entry.DeviceID) == "" {
		return errors.New("openbao: device id is required")
	}
	if strings.TrimSpace(entry.EncryptionKey) == "" {
		return errors.New("openbao: encryption key is required")
	}
	body := map[string]any{"data": entry}
	if _, err := c.do(ctx, http.MethodPost, c.kvURL(entry.DeviceID), body); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("openbao: KV mount %q is not available or not writable (HTTP 404)", c.cfg.Mount)
		}
		return err
	}
	return nil
}

// Get reads the escrow entry for deviceID.
func (c *Client) Get(ctx context.Context, deviceID string) (*Entry, error) {
	if strings.TrimSpace(deviceID) == "" {
		return nil, errors.New("openbao: device id is required")
	}
	raw, err := c.do(ctx, http.MethodGet, c.kvURL(deviceID), nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data struct {
			Data Entry `json:"data"`
			Meta struct {
				Version int `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("openbao: could not parse the KV reply: %w", err)
	}
	entry := envelope.Data.Data
	if entry.EncryptionKey == "" {
		return nil, fmt.Errorf("openbao: entry %s has no encryption_key", c.Path(deviceID))
	}
	if entry.DeviceID == "" {
		entry.DeviceID = deviceID
	}
	return &entry, nil
}

func (c *Client) kvURL(deviceID string) string {
	return c.urlFor("/v1", c.cfg.Mount, "data", c.cfg.PathPrefix, deviceID)
}

func (c *Client) loginURL() string {
	return c.urlFor("/v1", "auth", c.cfg.AuthMount, "login")
}

// urlFor joins parts onto the configured base URL, preserving any path prefix
// in the address (for a reverse proxy that serves OpenBao under /bao, say).
func (c *Client) urlFor(parts ...string) string {
	u := *c.base
	all := append([]string{u.Path}, parts...)
	u.Path = path.Join(all...)
	return u.String()
}

// do performs an authenticated request, logging in first if needed. A 403 on
// an AppRole client triggers one re-login before the error is returned.
func (c *Client) do(ctx context.Context, method, target string, body any) ([]byte, error) {
	token, err := c.authToken(ctx)
	if err != nil {
		return nil, err
	}
	status, raw, err := c.request(ctx, method, target, body, token)
	if err == nil && status == http.StatusForbidden && c.cfg.Token == "" {
		// A cached AppRole token may simply have expired.
		if _, loginErr := c.login(ctx); loginErr == nil {
			token, _ = c.authToken(ctx)
			return c.requestChecked(ctx, method, target, body, token)
		}
	}
	if err != nil {
		return nil, err
	}
	return checkResponse(status, raw)
}

func (c *Client) authToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	if token != "" {
		return token, nil
	}
	if c.cfg.Token != "" {
		return c.cfg.Token, nil
	}
	return c.login(ctx)
}

func (c *Client) login(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body := map[string]string{"role_id": c.cfg.RoleID, "secret_id": c.cfg.SecretID}
	status, raw, err := c.request(ctx, http.MethodPost, c.loginURL(), body, "")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		// Do not echo the body: a login failure can name the role id.
		return "", fmt.Errorf("openbao: AppRole login failed with HTTP %d", status)
	}
	var reply struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return "", fmt.Errorf("openbao: could not parse the AppRole login reply: %w", err)
	}
	if reply.Auth.ClientToken == "" {
		return "", errors.New("openbao: AppRole login returned no client token")
	}
	c.token = reply.Auth.ClientToken
	return c.token, nil
}

// requestChecked retries a request and converts the response to an error.
func (c *Client) requestChecked(ctx context.Context, method, target string, body any, token string) ([]byte, error) {
	status, raw, err := c.request(ctx, method, target, body, token)
	if err != nil {
		return nil, err
	}
	return checkResponse(status, raw)
}

func (c *Client) request(ctx context.Context, method, target string, body any, token string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if c.cfg.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", c.cfg.Namespace)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("openbao: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("openbao: could not read the reply: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// checkResponse maps a status code onto a result or a sentinel error. The body
// is never included: it can contain secret material.
func checkResponse(status int, raw []byte) ([]byte, error) {
	switch {
	case status >= 200 && status < 300:
		return raw, nil
	case status == http.StatusNotFound:
		return nil, ErrNotFound
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		return nil, fmt.Errorf("openbao: authentication or policy rejected the request (HTTP %d)", status)
	default:
		return nil, fmt.Errorf("openbao: unexpected HTTP %d", status)
	}
}

func normalizeAddress(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("openbao: invalid address: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, errors.New("openbao: address must include a scheme and host, e.g. https://openbao.example")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Host)) {
		return nil, fmt.Errorf("openbao: refusing plaintext HTTP to %s; use https (http is allowed only for localhost)", u.Host)
	}
	return u, nil
}

func isLoopback(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func tlsConfigFor(caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(caFile) == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("openbao: could not read ca_file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("openbao: ca_file %s contains no PEM certificates", caFile)
	}
	cfg.RootCAs = pool
	return cfg, nil
}
