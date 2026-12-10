//go:build e2e

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package e2e

import (
	acpv1 "azappconfig/provider/api/v1"
	"os"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azappconfig/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The live tests run against the current kubeconfig context, where the provider is already deployed.
var (
	config struct {
		endpoint       string
		namespace      string
		serviceAccount string
	}
	kubeClient  client.Client
	azureClient *azappconfig.Client
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)
	RunSpecs(t, "Live App Configuration Suite")
}

var _ = BeforeSuite(func(ctx SpecContext) {
	config.endpoint = requiredEnv("E2E_APPCONFIG_ENDPOINT")
	config.namespace = requiredEnv("E2E_NAMESPACE")
	config.serviceAccount = requiredEnv("E2E_SERVICE_ACCOUNT")

	restConfig, err := ctrl.GetConfig()
	Expect(err).NotTo(HaveOccurred())
	scheme := runtime.NewScheme()
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	Expect(acpv1.AddToScheme(scheme)).To(Succeed())
	kubeClient, err = client.New(restConfig, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(kubeClient.Get(ctx, client.ObjectKey{Namespace: config.namespace, Name: config.serviceAccount}, &corev1.ServiceAccount{})).
		To(Succeed(), "the workload identity service account must already exist")

	credential, err := azidentity.NewAzureCLICredential(nil)
	Expect(err).NotTo(HaveOccurred())
	azureClient, err = azappconfig.NewClient(config.endpoint, credential, nil)
	Expect(err).NotTo(HaveOccurred())
}, NodeTimeout(time.Minute))

func requiredEnv(name string) string {
	value := os.Getenv(name)
	Expect(value).NotTo(BeEmpty(), "%s is required for live tests", name)
	return value
}
