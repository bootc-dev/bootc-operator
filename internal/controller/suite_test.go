// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/pullsecret"
	testutil "github.com/bootc-dev/bootc-operator/test/util"
)

var (
	testEnv         *envtest.Environment
	k8sClient       client.Client
	testReconciler  *BootcNodePoolReconciler
	testCache       objectLister
	testSecretCache client.Reader
)

// TODO: TestMain starts envtest and the manager unconditionally, which means
// pure unit tests (e.g. TestClassifyNode) pay the startup cost even though
// they don't need it. Consider lazy initialization (e.g. sync.Once) so the
// environment is only started when a test actually uses k8sClient.
func TestMain(m *testing.M) {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

	if err := bootcv1alpha1.AddToScheme(scheme.Scheme); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to add scheme: %v\n", err)
		os.Exit(1)
	}

	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{karpenterNodeClaimCRD()},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := testEnv.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to start envtest: %v\n", err)
		os.Exit(1)
	}

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create client: %v\n", err)
		os.Exit(1)
	}

	// Start a manager with the reconciler so controller logic runs
	// against the envtest API server.
	pullSecretNamespaces := []string{testutil.OperatorNamespaceName}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
		Cache: cache.Options{
			ByObject: SecretCacheByObject(pullSecretNamespaces),
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create manager: %v\n", err)
		os.Exit(1)
	}

	if err := pullsecret.IndexPoolPullSecretRef(
		context.Background(),
		mgr.GetFieldIndexer(),
	); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to index pools by pull secret: %v\n", err)
		os.Exit(1)
	}

	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create Kubernetes clientset: %v\n", err)
		os.Exit(1)
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testutil.OperatorNamespaceName}}
	if err := k8sClient.Create(context.Background(), ns); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create event namespace: %v\n", err)
		os.Exit(1)
	}

	testCache = mgr.GetCache()
	testSecretCache = mgr.GetCache()

	testReconciler = &BootcNodePoolReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		KubeClient:           kubeClient,
		EventNamespace:       testutil.OperatorNamespaceName,
		PullSecretNamespaces: pullSecretNamespaces,
	}
	if err := testReconciler.SetupWithManager(mgr); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to setup reconciler: %v\n", err)
		os.Exit(1)
	}

	mgrCtx, mgrCancel := context.WithCancel(context.Background())

	mgrDone := make(chan struct{})
	go func() {
		defer close(mgrDone)
		if err := mgr.Start(mgrCtx); err != nil {
			fmt.Fprintf(os.Stderr, "Manager exited with error: %v\n", err)
			os.Exit(1)
		}
	}()

	code := m.Run()

	// Stop the manager; this implicitly tests that it can shut down cleanly.
	mgrCancel()
	<-mgrDone

	if err := testEnv.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to stop envtest: %v\n", err)
	}

	os.Exit(code)
}

func karpenterNodeClaimCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "nodeclaims.karpenter.sh"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "karpenter.sh",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "nodeclaims",
				Singular: "nodeclaim",
				Kind:     "NodeClaim",
			},
			Scope: apiextensionsv1.ClusterScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Served:  true,
					Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{
						OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
							Type:                   "object",
							XPreserveUnknownFields: boolPtr(true),
						},
					},
				},
			},
		},
	}
}

func boolPtr(value bool) *bool { return &value }
