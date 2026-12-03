// SPDX-License-Identifier: Apache-2.0

// Package metricstls supplies live certificates for the metrics endpoint.
package metricstls

import (
	"context"
	"crypto/tls"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Provider reads a configured Secret on every TLS handshake. Errors fail closed;
// a subsequently repaired or rotated Secret is used without restarting.
type Provider struct {
	Reader    client.Reader
	Namespace string
	Name      string
	Log       logr.Logger
	limiter   *rate.Limiter
}

// NewProvider creates a provider. Reader must be the manager cache, assigned
// before starting the manager (the cache does not exist until NewManager returns).
func NewProvider(namespace, name string, log logr.Logger) *Provider {
	return &Provider{
		Namespace: namespace,
		Name:      name,
		Log:       log,
		limiter:   rate.NewLimiter(rate.Every(time.Minute), 1),
	}
}

// GetCertificate is passed to tls.Config.GetCertificate by the metrics server.
func (p *Provider) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	var secret corev1.Secret
	err := p.Reader.Get(context.Background(), client.ObjectKey{
		Namespace: p.Namespace,
		Name:      p.Name,
	}, &secret)
	if err == nil {
		var cert tls.Certificate
		cert, err = tls.X509KeyPair(
			secret.Data[corev1.TLSCertKey],
			secret.Data[corev1.TLSPrivateKeyKey],
		)
		if err == nil {
			return &cert, nil
		}
	}
	err = fmt.Errorf("metrics TLS Secret %s/%s: %w", p.Namespace, p.Name, err)
	if p.limiter.Allow() {
		p.Log.Error(err, "Cannot serve metrics TLS certificate")
	}
	return nil, err
}
