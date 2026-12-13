package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"softafrique-backup-agent/internal/config"
	"softafrique-backup-agent/internal/openbao"
	"softafrique-backup-agent/internal/secret"
	"softafrique-backup-agent/internal/status"
)

const escrowDeviceID = "dev-01HQ8K2M4P"

func newOpenBaoTestAgent(t *testing.T, dir string) (*Agent, *config.Config, *openbao.Entry, *bool, *string) {
	t.Helper()
	tokenFile := filepath.Join(dir, "openbao-token")
	if err := os.WriteFile(tokenFile, []byte("agent-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stored openbao.Entry
	var writeSeen bool
	var rawBody string

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/secret/data/softafrique/backup-agent/devices/"+escrowDeviceID, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Vault-Token"); got != "agent-token" {
			t.Errorf("X-Vault-Token = %q, want agent-token", got)
		}
		switch r.Method {
		case http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("reading escrow body: %v", err)
			}
			rawBody = string(body)
			var decoded struct {
				Data openbao.Entry `json:"data"`
			}
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Errorf("decoding escrow body: %v", err)
			}
			stored = decoded.Data
			writeSeen = true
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
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.StatusFile = filepath.Join(dir, "status.json")
	cfg.OpenBao = &config.OpenBaoConfig{
		Address:    srv.URL,
		TokenFile:  tokenFile,
		PathPrefix: openbao.DefaultPathPrefix,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a := New(cfg, status.NewStore(cfg.StatusFile), discardLogger())
	a.Version = "0.2.36-test"
	return a, cfg, &stored, &writeSeen, &rawBody
}

func TestEscrowSendsOnlyTheKeyAndMetadata(t *testing.T) {
	dir := t.TempDir()
	a, cfg, stored, writeSeen, rawBody := newOpenBaoTestAgent(t, dir)

	creds := &secret.Credentials{
		DeviceID:       escrowDeviceID,
		DevicePassword: "device-password-must-not-be-escrowed",
		EncryptionKey:  "escrowed-encryption-key",
		Repository:     "rest:https://backup.softafrique.net/" + escrowDeviceID,
		Tenant:         "acme",
		BackupPath:     `D:\CustomerData`,
		Server:         "https://backup.softafrique.net/api/v1",
		EnrolledAt:     status.Now(),
	}
	if err := cfg.SecretStore().Save(creds); err != nil {
		t.Fatal(err)
	}

	entry, err := a.Escrow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if entry.EncryptionKey != "escrowed-encryption-key" || entry.Tenant != "acme" {
		t.Errorf("unexpected escrow entry: %+v", entry)
	}
	if !*writeSeen {
		t.Fatal("no escrow write reached OpenBao")
	}
	if strings.Contains(*rawBody, "device-password-must-not-be-escrowed") {
		t.Errorf("device password leaked into the escrow write: %s", *rawBody)
	}
	if stored.EncryptionKey != "escrowed-encryption-key" || stored.BackupPath != `D:\CustomerData` {
		t.Errorf("unexpected stored entry: %+v", stored)
	}

	key, err := a.FetchEscrowedKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if key != "escrowed-encryption-key" {
		t.Errorf("recovered key = %q", key)
	}
}

func TestFetchEscrowedKeyAfterReimageUsesConfiguredDeviceID(t *testing.T) {
	dir := t.TempDir()
	a, cfg, stored, _, _ := newOpenBaoTestAgent(t, dir)
	*stored = openbao.Entry{DeviceID: escrowDeviceID, EncryptionKey: "recovered-key"}
	cfg.DeviceID = escrowDeviceID

	// A reimaged machine has no credentials blob, so this must not require one.
	if cfg.SecretStore().Exists() {
		t.Fatal("test setup must not leave credentials behind")
	}
	key, err := a.FetchEscrowedKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if key != "recovered-key" {
		t.Errorf("recovered key = %q", key)
	}
}
