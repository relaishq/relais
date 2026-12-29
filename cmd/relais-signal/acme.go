package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

const (
	// The manager forgets a failed order after one minute. These waits also stay
	// within the failed validations that a public authority allows per hour.
	acmeFirstRetry = 2 * time.Minute
	acmeLastRetry  = time.Hour
	acmeCheck      = 6 * time.Hour
)

var acmeDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (c config) validateACME() error {
	if c.ACMEDomain == "" {
		if c.ACMECache != "" || c.ACMEDirectory != "" {
			return errors.New("-acme-cache and -acme-directory require -acme-domain")
		}
		return nil
	}
	if c.CertFile != "" || c.CertOut != "" || c.AdvertiseIPs != "" {
		return errors.New("-acme-domain excludes -cert, -cert-out and -advertise-ips")
	}
	if len(c.ACMEDomain) > 253 || !acmeDomain.MatchString(c.ACMEDomain) {
		return errors.New("-acme-domain requires one lowercase DNS name")
	}
	if !filepath.IsAbs(c.ACMECache) {
		return errors.New("-acme-domain requires -acme-cache with an absolute path")
	}
	if c.ACMEDirectory != "" {
		if u, err := url.Parse(c.ACMEDirectory); err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("-acme-directory requires an HTTPS URL")
		}
	}
	return nil
}

// acmeCertificate serves the certificate that a public authority issues for one
// domain. Only keep orders the first one, so a caller cannot cause an order.
type acmeCertificate struct {
	domain  string
	manager *autocert.Manager
	ready   atomic.Bool
	retry   time.Duration // before the second order
}

func newACMECertificate(c config) (*acmeCertificate, error) {
	directory := c.ACMEDirectory
	if directory == "" {
		directory = autocert.DefaultACMEDirectory
	}
	// The manager's cache does not name the authority. In one directory, a staging
	// certificate would stay in use after a change to the public authority.
	cache := autocert.DirCache(filepath.Join(c.ACMECache, url.QueryEscape(directory)))
	// The manager ignores a failed write of the first certificate. Every restart
	// would then order again, until the authority refuses.
	const probe = "write-check"
	if err := errors.Join(cache.Put(context.Background(), probe, make([]byte, 16<<10)), cache.Delete(context.Background(), probe)); err != nil {
		return nil, errors.New("-acme-cache is not writable")
	}
	return &acmeCertificate{domain: c.ACMEDomain, retry: acmeFirstRetry, manager: &autocert.Manager{
		Prompt:     autocert.AcceptTOS, // the operator accepts with -acme-domain
		Cache:      cache,
		HostPolicy: autocert.HostWhitelist(c.ACMEDomain),
		Client:     &acme.Client{DirectoryURL: directory, UserAgent: "relais-signal"},
	}}, nil
}

func (a *acmeCertificate) tlsConfig() *tls.Config {
	config := a.manager.TLSConfig()
	config.MinVersion = tls.VersionTLS12
	config.GetCertificate = a.get
	return config
}

func (a *acmeCertificate) get(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if len(hello.SupportedProtos) == 1 && hello.SupportedProtos[0] == acme.ALPNProto {
		return a.manager.GetCertificate(hello)
	}
	if !strings.EqualFold(hello.ServerName, a.domain) {
		return nil, errors.New("no certificate for this server name")
	}
	if !a.ready.Load() {
		return nil, errors.New("the certificate is not issued yet")
	}
	return a.current()
}

// current returns the stored certificate, or orders one if there is none. Its
// fixed key type means that callers cannot ask for a second certificate.
func (a *acmeCertificate) current() (*tls.Certificate, error) {
	return a.manager.GetCertificate(&tls.ClientHelloInfo{
		ServerName:   a.domain,
		CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
	})
}

// keep gets the first certificate, which also starts the manager's renewal. The
// manager does not report a failed renewal, so keep then checks the expiry.
func (a *acmeCertificate) keep(ctx context.Context) {
	retry := a.retry
	for {
		wait := acmeCheck
		cert, err := a.current()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			wait, retry = retry, min(2*retry, acmeLastRetry)
			// The manager hides the authority's reason, which is most often one of these.
			log.Printf("no certificate for %s: %v; check that its DNS record names this host and that TCP port 443 is open; next attempt in %v", a.domain, err, wait)
		case !a.ready.Swap(true):
			log.Printf("certificate for %s is valid until %s", a.domain, cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
		case renewalLate(cert, time.Now()):
			log.Printf("certificate for %s was not renewed and ends at %s", a.domain, cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// renewalLate is true in the last quarter of the certificate's lifetime, and at
// most 22 days before its end. The manager starts to renew in the last third, and
// at most 30 days before the end.
func renewalLate(cert *tls.Certificate, now time.Time) bool {
	return cert.Leaf.NotAfter.Sub(now) < min(cert.Leaf.NotAfter.Sub(cert.Leaf.NotBefore)/4, 22*24*time.Hour)
}
