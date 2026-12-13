package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"softafrique-backup-agent/internal/openbao"
	"softafrique-backup-agent/internal/secret"
	"softafrique-backup-agent/internal/status"
)

// ErrOpenBaoNotConfigured means the config has no openbao section, so there is
// nothing to escrow to or recover from.
var ErrOpenBaoNotConfigured = errors.New("OpenBao is not configured on this device")

// openBaoClient builds a client from the config, reading the AppRole secret id
// or token from its file. The secret is used once to authenticate and is not
// retained by the agent.
func (a *Agent) openBaoClient() (*openbao.Client, error) {
	o := a.cfg.OpenBao
	if !o.Configured() {
		return nil, ErrOpenBaoNotConfigured
	}
	cfg := openbao.Config{
		Address:    o.Address,
		Mount:      o.Mount,
		PathPrefix: o.PathPrefix,
		Namespace:  o.Namespace,
		RoleID:     o.RoleID,
		CACertFile: o.CACertFile,
	}
	if strings.TrimSpace(o.RoleID) != "" {
		secretID, err := readSecretFile(o.SecretIDFile)
		if err != nil {
			return nil, err
		}
		cfg.SecretID = secretID
	}
	if strings.TrimSpace(o.TokenFile) != "" {
		token, err := readSecretFile(o.TokenFile)
		if err != nil {
			return nil, err
		}
		cfg.Token = token
	}
	return openbao.New(cfg)
}

// escrowCredentials writes creds to OpenBao. It is used at enrollment and by
// the explicit escrow command.
func (a *Agent) escrowCredentials(ctx context.Context, creds *secret.Credentials, agentVersion string) (*openbao.Entry, error) {
	client, err := a.openBaoClient()
	if err != nil {
		return nil, err
	}
	entry := openbao.Entry{
		DeviceID:      creds.DeviceID,
		EncryptionKey: creds.EncryptionKey,
		Tenant:        creds.Tenant,
		Repository:    secret.SanitizeURL(creds.Repository),
		BackupPath:    creds.BackupPath,
		AgentVersion:  agentVersion,
		EscrowedAt:    status.Now(),
	}
	if err := client.Put(ctx, entry); err != nil {
		return nil, err
	}
	return &entry, nil
}

// Escrow sends this device's encryption key to OpenBao now. It is idempotent:
// a later call overwrites the entry with the same key and fresh metadata.
func (a *Agent) Escrow(ctx context.Context) (*openbao.Entry, error) {
	if err := a.load(); err != nil {
		return nil, err
	}
	creds := a.credentials()
	if creds == nil {
		return nil, ErrNotEnrolled
	}
	entry, err := a.escrowCredentials(ctx, creds, a.Version)
	if err != nil {
		return nil, err
	}
	a.log.Info("escrowed the encryption key in OpenBao",
		"device_id", entry.DeviceID,
		"path", strings.TrimRight(a.cfg.OpenBao.PathPrefix, "/")+"/"+entry.DeviceID)
	return entry, nil
}

// FetchEscrowedKey reads this device's encryption key from OpenBao. It works on
// a reimaged machine with no local credentials, using the device id from the
// config in that case; the key is never logged.
func (a *Agent) FetchEscrowedKey(ctx context.Context) (string, error) {
	deviceID := a.DeviceID()
	if deviceID == "" {
		// Best effort: on an enrolled device the id lives only in the sealed
		// blob, so recover-key must read it from there. On a reimaged machine
		// load fails and the configured device_id is used instead.
		if err := a.load(); err == nil {
			deviceID = a.DeviceID()
		}
	}
	if deviceID == "" {
		deviceID = strings.TrimSpace(a.cfg.DeviceID)
	}
	if deviceID == "" {
		return "", errors.New("no device id is known: enroll first, or set device_id in the config")
	}
	client, err := a.openBaoClient()
	if err != nil {
		return "", err
	}
	entry, err := client.Get(ctx, deviceID)
	if err != nil {
		return "", fmt.Errorf("could not recover the escrowed key for %s: %w", deviceID, err)
	}
	if entry.DeviceID != "" && entry.DeviceID != deviceID {
		return "", fmt.Errorf("OpenBao returned an entry for %q, not the requested device %q", entry.DeviceID, deviceID)
	}
	return entry.EncryptionKey, nil
}

func readSecretFile(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("a secret file path is empty")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			return "", fmt.Errorf("could not inspect %s: %w", path, err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("%s is readable by other users; run: chmod 600 %s", path, path)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("could not read %s: %w", path, err)
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return v, nil
}
