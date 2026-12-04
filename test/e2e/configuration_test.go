//go:build e2e

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package e2e

import (
	acpv1 "azappconfig/provider/api/v1"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azappconfig/v2"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// setting is a key-value added under the fixture's key prefix. Label, contentType, and tags are optional.
type setting struct {
	key         string
	value       string
	label       string
	contentType string
	tags        map[string]*string
}

// fixture owns one provider, its ConfigMap, and the Azure settings under a key prefix unique to the fixture.
type fixture struct {
	name     string
	prefix   string
	settings []setting
	provider *acpv1.AzureAppConfigurationProvider
}

var _ = Describe("Live configuration projection", func() {
	var f *fixture

	BeforeEach(func() {
		name := "acp-e2e-" + uuid.NewString()
		f = &fixture{name: name, prefix: "e2e/" + name + "/"}
		DeferCleanup(func(ctx SpecContext) {
			if CurrentSpecReport().Failed() {
				f.logDiagnostics(ctx)
			}
			Expect(f.cleanup(ctx)).To(Succeed())
		}, NodeTimeout(2*time.Minute))
	})

	It("creates a ConfigMap with exactly the selected initial values and completes reconciliation", func(ctx SpecContext) {
		f.addSetting(ctx, setting{key: "Message", label: "baseline", value: "v1"})
		f.addSetting(ctx, setting{key: "Color", label: "baseline", value: "blue"})
		f.addSetting(ctx, setting{key: "Message", label: "other", value: "not-selected"})
		f.createProvider(ctx, func(spec *acpv1.AzureAppConfigurationProviderSpec) {
			spec.Configuration.Selectors[0].LabelFilter = to.Ptr("baseline")
		})

		f.waitForConfigMap(ctx, map[string]string{"Message": "v1", "Color": "blue"})
		Eventually(func() (acpv1.AppConfigurationSyncPhase, error) {
			observed := &acpv1.AzureAppConfigurationProvider{}
			err := kubeClient.Get(ctx, client.ObjectKeyFromObject(f.provider), observed)
			return observed.Status.Phase, err
		}).WithContext(ctx).Should(Equal(acpv1.PhaseComplete))
	}, SpecTimeout(4*time.Minute))

	It("refreshes the same ConfigMap after an Azure value changes", func(ctx SpecContext) {
		f.addSetting(ctx, setting{key: "Message", value: "v1"})
		f.createProvider(ctx, func(spec *acpv1.AzureAppConfigurationProviderSpec) {
			spec.Configuration.Refresh = &acpv1.DynamicConfigurationRefreshParameters{Enabled: true, Interval: "10s"}
		})
		initial := f.waitForConfigMap(ctx, map[string]string{"Message": "v1"})

		_, err := azureClient.SetSetting(ctx, f.prefix+"Message", to.Ptr("v2"), nil)
		Expect(err).NotTo(HaveOccurred())

		updated := f.waitForConfigMap(ctx, map[string]string{"Message": "v2"})
		Expect(updated.UID).To(Equal(initial.UID), "refresh should update rather than replace the ConfigMap")
	}, SpecTimeout(4*time.Minute))

	It("reconciles a selector change and removes values from the previous selection", func(ctx SpecContext) {
		f.addSetting(ctx, setting{key: "Message", label: "blue", value: "blue-value"})
		f.addSetting(ctx, setting{key: "BlueOnly", label: "blue", value: "blue-only"})
		f.addSetting(ctx, setting{key: "Message", label: "green", value: "green-value"})
		f.addSetting(ctx, setting{key: "GreenOnly", label: "green", value: "green-only"})
		f.createProvider(ctx, func(spec *acpv1.AzureAppConfigurationProviderSpec) {
			spec.Configuration.Selectors[0].LabelFilter = to.Ptr("blue")
		})
		initial := f.waitForConfigMap(ctx, map[string]string{"Message": "blue-value", "BlueOnly": "blue-only"})

		original := f.provider.DeepCopy()
		f.provider.Spec.Configuration.Selectors[0].LabelFilter = to.Ptr("green")
		Expect(kubeClient.Patch(ctx, f.provider, client.MergeFrom(original))).To(Succeed())

		updated := f.waitForConfigMap(ctx, map[string]string{"Message": "green-value", "GreenOnly": "green-only"})
		Expect(updated.UID).To(Equal(initial.UID))
	}, SpecTimeout(4*time.Minute))
})

func (f *fixture) addSetting(ctx context.Context, s setting) {
	// Record intent before the request so cleanup also covers a lost success response.
	f.settings = append(f.settings, s)
	_, err := azureClient.AddSetting(ctx, f.prefix+s.key, &s.value, &azappconfig.AddSettingOptions{
		Label:       optional(s.label),
		ContentType: optional(s.contentType),
		Tags:        s.tags,
	})
	Expect(err).NotTo(HaveOccurred())
}

// createProvider creates a provider that loads the fixture's unlabeled key-values, with the fixture prefix trimmed,
// into a ConfigMap named after the fixture. customize, if not nil, adjusts the spec for a scenario.
func (f *fixture) createProvider(ctx context.Context, customize func(*acpv1.AzureAppConfigurationProviderSpec)) {
	f.provider = &acpv1.AzureAppConfigurationProvider{
		ObjectMeta: metav1.ObjectMeta{
			Name:      f.name,
			Namespace: config.namespace,
		},
		Spec: acpv1.AzureAppConfigurationProviderSpec{
			Endpoint: to.Ptr(config.endpoint),
			Target: acpv1.ConfigurationGenerationParameters{
				ConfigMapName: f.name,
			},
			Auth: &acpv1.AzureAppConfigurationProviderAuth{
				WorkloadIdentity: &acpv1.WorkloadIdentityParameters{
					ServiceAccountName: to.Ptr(config.serviceAccount),
				},
			},
			Configuration: acpv1.AzureAppConfigurationKeyValueOptions{
				Selectors:       []acpv1.Selector{{KeyFilter: to.Ptr(f.prefix + "*")}},
				TrimKeyPrefixes: []string{f.prefix},
			},
		},
	}
	if customize != nil {
		customize(&f.provider.Spec)
	}
	Expect(kubeClient.Create(ctx, f.provider)).To(Succeed())
}

func (f *fixture) waitForConfigMap(ctx context.Context, expected map[string]string) corev1.ConfigMap {
	var result corev1.ConfigMap
	Eventually(func() (map[string]string, error) {
		err := kubeClient.Get(ctx, client.ObjectKey{Namespace: config.namespace, Name: f.name}, &result)
		return result.Data, err
	}).WithContext(ctx).Should(Equal(expected))
	Expect(metav1.IsControlledBy(&result, f.provider)).To(BeTrue(), "the tested provider must own the output")
	return result
}

func (f *fixture) logDiagnostics(ctx context.Context) {
	provider := &acpv1.AzureAppConfigurationProvider{}
	if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: config.namespace, Name: f.name}, provider); err != nil {
		fmt.Fprintf(GinkgoWriter, "Cannot read provider %s status: %v\n", f.name, err)
	} else {
		fmt.Fprintf(GinkgoWriter, "Provider %s status: %+v\n", f.name, provider.Status)
	}
	events := &corev1.EventList{}
	if err := kubeClient.List(ctx, events, client.InNamespace(config.namespace),
		client.MatchingFields{"involvedObject.name": f.name}); err != nil {
		fmt.Fprintf(GinkgoWriter, "Cannot read fixture events: %v\n", err)
	} else {
		for _, event := range events.Items {
			fmt.Fprintf(GinkgoWriter, "Event %s: %s\n", event.Reason, event.Message)
		}
	}
}

// cleanup deletes the provider, whose ConfigMap is then garbage collected, and the fixture's settings.
// Deleting a setting that does not exist succeeds.
func (f *fixture) cleanup(ctx context.Context) error {
	provider := &acpv1.AzureAppConfigurationProvider{ObjectMeta: metav1.ObjectMeta{Name: f.name, Namespace: config.namespace}}
	failures := []error{client.IgnoreNotFound(kubeClient.Delete(ctx, provider))}
	for _, s := range f.settings {
		_, err := azureClient.DeleteSetting(ctx, f.prefix+s.key, &azappconfig.DeleteSettingOptions{Label: optional(s.label)})
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// optional returns nil for an empty string, because the SDK sends a non-nil empty string to the service.
func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
