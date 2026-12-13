package config

import (
	"errors"
	"fmt"
	"strings"

	"softafrique-backup-agent/internal/openbao"
)

// OpenBaoConfig configures escrow and recovery through the centralized OpenBao.
//
// The address and mount are not secrets. The AppRole secret id and any
// pre-issued token are referenced by file so they never appear in this YAML:
// config.yaml is readable by administrators and is written by the installer.
type OpenBaoConfig struct {
	// Address is the OpenBao base URL, e.g. https://openbao.softafrique.net.
	Address string `yaml:"address"`

	// Mount is the KV v2 mount. Defaults to "secret".
	Mount string `yaml:"mount"`

	// PathPrefix holds one entry per device beneath the mount. Defaults to
	// "softafrique/backup-agent/devices".
	PathPrefix string `yaml:"path_prefix"`

	// Namespace is sent as X-Vault-Namespace. Optional.
	Namespace string `yaml:"namespace"`

	// RoleID is the AppRole role id. Set it with SecretIDFile, or set
	// TokenFile instead, but not both.
	RoleID string `yaml:"role_id"`

	// SecretIDFile is the path to a file containing the AppRole secret id. It
	// must be readable only by SYSTEM and Administrators.
	SecretIDFile string `yaml:"secret_id_file"`

	// TokenFile is the path to a file containing a pre-issued token. Use it
	// instead of AppRole for environments that cannot log in.
	TokenFile string `yaml:"token_file"`

	// CACertFile optionally holds the PEM certificate(s) that sign the OpenBao
	// listener, for an internal CA that is not in the system trust store.
	CACertFile string `yaml:"ca_file"`

	// Required makes a failed escrow fail enrollment. Leave it off so a
	// temporary OpenBao outage cannot stop a device from protecting data: the
	// gateway still holds its own copy of the key.
	Required bool `yaml:"required"`
}

// Configured reports whether OpenBao escrow was asked for.
func (o *OpenBaoConfig) Configured() bool {
	return o != nil && strings.TrimSpace(o.Address) != ""
}

func applyOpenBaoDefaults(o *OpenBaoConfig) {
	if o == nil {
		return
	}
	if o.Mount == "" {
		o.Mount = openbao.DefaultMount
	}
	if o.PathPrefix == "" {
		o.PathPrefix = openbao.DefaultPathPrefix
	}
	o.Address = strings.TrimRight(strings.TrimSpace(o.Address), "/")
}

func validateOpenBao(o *OpenBaoConfig) error {
	if o == nil {
		return nil
	}
	if strings.TrimSpace(o.Address) == "" {
		return errors.New("config: openbao.address must not be empty when the openbao section is present")
	}
	hasToken := strings.TrimSpace(o.TokenFile) != ""
	hasRole := strings.TrimSpace(o.RoleID) != ""
	hasSecret := strings.TrimSpace(o.SecretIDFile) != ""
	if hasToken && (hasRole || hasSecret) {
		return errors.New("config: openbao accepts token_file or AppRole role_id/secret_id_file, not both")
	}
	if !hasToken && !(hasRole && hasSecret) {
		return errors.New("config: openbao needs token_file or both role_id and secret_id_file")
	}
	if hasRole != hasSecret {
		return fmt.Errorf("config: openbao.role_id and openbao.secret_id_file must be set together")
	}
	return nil
}
