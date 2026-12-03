// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/controller/metricstls"
	testutil "github.com/bootc-dev/bootc-operator/test/util"
)

func TestMetricsTLSSecretRotation(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	const name = "metrics-tls-rotation"
	provider := metricstls.NewProvider(testutil.OperatorNamespaceName, name, log.Log)
	provider.Reader = testSecretCache
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	g.Expect(err).NotTo(HaveOccurred())
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	}
	go func() {
		_ = server.Serve(
			tls.NewListener(listener, &tls.Config{GetCertificate: provider.GetCertificate}),
		)
	}()
	t.Cleanup(func() { g.Expect(server.Close()).To(Succeed()) })

	handshake := func() ([]byte, error) {
		// #nosec G402 -- Test must inspect certificates from both valid and invalid Secret states.
		conn, err := tls.DialWithDialer(
			&net.Dialer{Timeout: time.Second},
			"tcp",
			listener.Addr().String(),
			&tls.Config{InsecureSkipVerify: true},
		)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close test TLS connection: %v", err)
			}
		}()
		return conn.ConnectionState().PeerCertificates[0].Raw, nil
	}
	_, err = handshake()
	g.Expect(err).To(HaveOccurred(), "missing Secret must not use a self-signed certificate")

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testutil.OperatorNamespaceName},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"tls.crt": []byte("invalid"), "tls.key": []byte("invalid")},
	}
	g.Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	t.Cleanup(func() { g.Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })
	_, err = handshake()
	g.Expect(err).To(HaveOccurred(), "invalid pair must fail closed")

	first := t.TempDir()
	second := t.TempDir()
	g.Expect(testutil.GenerateMetricsCertificates(first, testutil.OperatorNamespaceName)).
		To(Succeed())
	g.Expect(testutil.GenerateMetricsCertificates(second, testutil.OperatorNamespaceName)).
		To(Succeed())
	read := func(dir, name string) []byte {
		// #nosec G304 -- Both paths come from test-created temp directories and fixed names.
		data, err := os.ReadFile(filepath.Join(dir, name))
		g.Expect(err).NotTo(HaveOccurred())
		return data
	}
	waitForCache := func() {
		g.Eventually(func() (map[string][]byte, error) {
			var cached corev1.Secret
			err := provider.Reader.Get(ctx, client.ObjectKeyFromObject(secret), &cached)
			return cached.Data, err
		}, 10*time.Second).Should(Equal(secret.Data))
	}
	secret.Data = map[string][]byte{"tls.crt": read(first, "tls.crt")}
	g.Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	waitForCache()
	_, err = handshake()
	g.Expect(err).To(HaveOccurred(), "missing key must fail closed")
	secret.Data["tls.key"] = read(second, "tls.key")
	g.Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	waitForCache()
	_, err = handshake()
	g.Expect(err).To(HaveOccurred(), "mismatched key pair must fail closed")
	secret.Data["tls.key"] = read(first, "tls.key")
	g.Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	var original []byte
	g.Eventually(func() ([]byte, error) { return handshake() }, 10*time.Second).ShouldNot(BeEmpty())
	original, err = handshake()
	g.Expect(err).NotTo(HaveOccurred())
	secret.Data["tls.crt"] = read(second, "tls.crt")
	secret.Data["tls.key"] = read(second, "tls.key")
	g.Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	g.Eventually(func() (bool, error) {
		cert, err := handshake()
		return !bytes.Equal(cert, original), err
	}, 10*time.Second).Should(BeTrue(), "rotated certificate must be served without restart")
}

func TestMetricsTLSSecretRefValidation(t *testing.T) {
	g := NewWithT(t)
	for _, name := range []string{"", "Bad_Name", "contains/slash"} {
		cfg := &bootcv1alpha1.BootcOperatorConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "metrics-validation"},
			Spec: bootcv1alpha1.BootcOperatorConfigSpec{
				Controller: &bootcv1alpha1.OperatorControllerConfig{
					Metrics: &bootcv1alpha1.OperatorMetricsConfig{
						TLSSecretRef: &bootcv1alpha1.LocalSecretReference{Name: name},
					},
				},
			},
		}
		err := k8sClient.Create(context.Background(), cfg)
		g.Expect(err).
			To(MatchError(apierrors.IsInvalid, "IsInvalid"), "invalid Secret name %q", name)
	}
	// A valid ref is accepted even if the Secret does not exist yet.
	cfg := &bootcv1alpha1.BootcOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "metrics-validation"},
		Spec: bootcv1alpha1.BootcOperatorConfigSpec{
			Controller: &bootcv1alpha1.OperatorControllerConfig{
				Metrics: &bootcv1alpha1.OperatorMetricsConfig{
					TLSSecretRef: &bootcv1alpha1.LocalSecretReference{Name: "pending-cert"},
				},
			},
		},
	}
	g.Expect(k8sClient.Create(context.Background(), cfg)).To(Succeed())
	t.Cleanup(func() { g.Expect(k8sClient.Delete(context.Background(), cfg)).To(Succeed()) })
	g.Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cfg), cfg)).
		To(Succeed())
}
