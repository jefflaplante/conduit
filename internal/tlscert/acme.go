package tlscert

import (
	"crypto/tls"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// newACME obtains and renews certificates from an ACME certificate
// authority using the TLS-ALPN-01 challenge, which is answered on the TLS
// listener itself.
//
// That challenge only works if the authority can reach this listener on
// port 443 under each configured domain. For Let's Encrypt that means the
// gateway is reachable from the internet. For a gateway that is not, point
// directory_url at a private ACME authority that can reach it, or use
// mode "files" with certificates renewed by something else.
func newACME(base *tls.Config, opts ACMEOptions) (*Source, error) {
	var domains []string
	for _, d := range opts.Domains {
		if d = strings.TrimSpace(d); d != "" {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		return nil, errors.New("tls: mode \"acme\" needs at least one entry in acme.domains")
	}
	if opts.CacheDir == "" {
		return nil, errors.New("tls: no directory for the ACME certificate cache")
	}
	manager := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(domains...),
		Cache:      autocert.DirCache(opts.CacheDir),
		Email:      opts.Email,
	}
	authority := "Let's Encrypt"
	if opts.DirectoryURL != "" {
		manager.Client = &acme.Client{DirectoryURL: opts.DirectoryURL}
		authority = opts.DirectoryURL
	}
	base.GetCertificate = manager.GetCertificate
	base.NextProtos = []string{"http/1.1", acme.ALPNProto}
	return &Source{
		Config:  base,
		Summary: fmt.Sprintf("automatic certificates from %s for %s", authority, strings.Join(domains, ", ")),
	}, nil
}
