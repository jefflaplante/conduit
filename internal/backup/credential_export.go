package backup

import "conduit/internal/config"

// CredentialPaths lists every credential file or directory cfg names
// (see credentialPaths), resolved against configPath's directory. Used by
// the install inventory, so that it marks the same files as secrets that a
// backup does.
func CredentialPaths(cfg *config.Config, configPath string) ([]string, error) {
	resolve, err := configResolver(configPath)
	if err != nil {
		return nil, err
	}
	return credentialPaths(cfg, resolve), nil
}
