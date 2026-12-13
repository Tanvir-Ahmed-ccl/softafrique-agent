package openbao

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestClient(t *testing.T, h http.HandlerFunc, cfg Config) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg.Address = srv.URL
	cfg.Timeout = 5 * time.Second
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestAppRoleLoginThenEscrowAndRecover(t *testing.T) {
	const deviceID = "dev-01HQ8K2M4P"
	const key = "escrowed-key-value"
	var stored Entry

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/approle/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("login method = %s, want POST", r.Method)
		}
		var body struct {
			RoleID   string `json:"role_id"`
			SecretID string `json:"secret_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding login body: %v", err)
		}
		if body.RoleID != "role-1" || body.SecretID != "secret-1" {
			t.Errorf("unexpected AppRole credentials: %+v", body)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"auth": map[string]any{"client_token": "tok-1"},
		})
	})
	mux.HandleFunc("/v1/secret/data/softafrique/backup-agent/devices/"+deviceID, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Vault-Token"); got != "tok-1" {
			t.Errorf("X-Vault-Token = %q, want tok-1", got)
		}
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Data Entry `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding put body: %v", err)
			}
			stored = body.Data
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"data":     stored,
					"metadata": map[string]any{"version": 1},
				},
			})
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})

	c, _ := newTestClient(t, mux.ServeHTTP, Config{RoleID: "role-1", SecretID: "secret-1"})

	entry := Entry{
		DeviceID:      deviceID,
		EncryptionKey: key,
		Tenant:        "acme",
		Repository:    "rest:https://backup.softafrique.net/" + deviceID,
		BackupPath:    `D:\CustomerData`,
		AgentVersion:  "0.2.36",
		EscrowedAt:    "2026-12-13T00:00:00Z",
	}
	if err := c.Put(context.Background(), entry); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := c.Get(context.Background(), deviceID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EncryptionKey != key || got.Tenant != "acme" || got.BackupPath != `D:\CustomerData` {
		t.Errorf("round-trip mismatch: %+v", got)
	}
	if c.Path(deviceID) != "softafrique/backup-agent/devices/"+deviceID {
		t.Errorf("Path = %q", c.Path(deviceID))
	}
}

func TestTokenAuthDoesNotLogin(t *testing.T) {
	loginCalled := false
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/approle/login", func(w http.ResponseWriter, r *http.Request) {
		loginCalled = true
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/v1/secret/data/softafrique/backup-agent/devices/dev-2", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Vault-Token"); got != "fixed-token" {
			t.Errorf("X-Vault-Token = %q, want fixed-token", got)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"data":     map[string]any{"device_id": "dev-2", "encryption_key": "k"},
				"metadata": map[string]any{"version": 1},
			},
		})
	})
	c, _ := newTestClient(t, mux.ServeHTTP, Config{Token: "fixed-token"})
	if _, err := c.Get(context.Background(), "dev-2"); err != nil {
		t.Fatal(err)
	}
	if loginCalled {
		t.Error("token authentication must not call the AppRole login endpoint")
	}
}

func TestGetNotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	c, _ := newTestClient(t, mux.ServeHTTP, Config{Token: "t"})
	_, err := c.Get(context.Background(), "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestErrorDoesNotEchoResponseBody(t *testing.T) {
	const secretBody = "encryption-key-must-not-leak"
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(secretBody))
	})
	c, _ := newTestClient(t, mux.ServeHTTP, Config{Token: "t"})
	_, err := c.Get(context.Background(), "dev-3")
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), secretBody) {
		t.Errorf("error leaked the response body: %v", err)
	}
}

func TestNewValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"no address", Config{Token: "t"}, "address is required"},
		{"no auth", Config{Address: "https://openbao.example"}, "token or AppRole"},
		{"both auth", Config{Address: "https://openbao.example", Token: "t", RoleID: "r", SecretID: "s"}, "not both"},
		{"partial approle", Config{Address: "https://openbao.example", RoleID: "r"}, "both role_id and secret_id"},
		{"plaintext remote", Config{Address: "http://openbao.example", Token: "t"}, "plaintext HTTP"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPutRejectsEmptyKey(t *testing.T) {
	c, err := New(Config{Address: "https://openbao.example", Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put(context.Background(), Entry{DeviceID: "dev-4"}); err == nil {
		t.Fatal("expected an error for an empty encryption key")
	}
}

func TestAddressPathPrefixIsPreserved(t *testing.T) {
	const deviceID = "dev-5"
	mux := http.NewServeMux()
	mux.HandleFunc("/bao/v1/secret/data/softafrique/backup-agent/devices/"+deviceID, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"data":     map[string]any{"device_id": deviceID, "encryption_key": "k"},
				"metadata": map[string]any{"version": 1},
			},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := New(Config{Address: srv.URL + "/bao", Token: "t", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(context.Background(), deviceID); err != nil {
		t.Fatalf("Get with a base path prefix: %v", err)
	}
}
