package rrtemporal

import (
	"crypto/tls"
	"crypto/x509"
	"os"

	"github.com/roadrunner-server/errors"
)

func initTLS(cfg *Config) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: cfg.TLS.ServerName,
	}

	if cfg.TLS.RootCA != "" {
		certPool, err := x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
		if certPool == nil {
			certPool = x509.NewCertPool()
		}

		rca, err := os.ReadFile(cfg.TLS.RootCA)
		if err != nil {
			return nil, err
		}

		if !certPool.AppendCertsFromPEM(rca) {
			return nil, errors.Errorf("failed to append root CA certificate from %q", cfg.TLS.RootCA)
		}

		tlsCfg.RootCAs = certPool
	}

	if cfg.TLS.Cert != "" && cfg.TLS.Key != "" && !cfg.TLS.UseH2C {
		tlsCfg.GetClientCertificate = getClientCertificate(cfg)
	}

	return tlsCfg, nil
}

// getClientCertificate returns a callback that reloads client certificates on each TLS handshake.
func getClientCertificate(cfg *Config) func(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return func(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(cfg.TLS.Cert, cfg.TLS.Key)
		if err != nil {
			return nil, err
		}

		return &cert, nil
	}
}
