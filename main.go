// Copyright Contributors to the Open Cluster Management project

/*


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/fips140"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	goruntime "runtime"

	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	configv1 "github.com/openshift/api/config/v1"
	"go.uber.org/zap/zapcore"
	admissionregistration "k8s.io/api/admissionregistration/v1"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	clusterapiv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	clusterapiv1beta2 "open-cluster-management.io/api/cluster/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	klusterletconfigv1alpha1 "github.com/stolostron/cluster-lifecycle-api/klusterletconfig/v1alpha1"
	discoveryv1 "github.com/stolostron/discovery/api/v1"
	"github.com/stolostron/discovery/controllers"
	"github.com/stolostron/discovery/pkg/ocm"
	"github.com/stolostron/discovery/pkg/version"
	agentv1 "github.com/stolostron/klusterlet-addon-controller/pkg/apis/agent/v1"
	corev1 "k8s.io/api/core/v1"
	clusterapiv1 "open-cluster-management.io/api/cluster/v1"
	// +kubebuilder:scaffold:imports
)

const (
	crdName = "discoveredclusters.discovery.open-cluster-management.io"

	// webhookRetryDelay is the delay between retries when webhook operations fail.
	// Set to 5 seconds to balance between quick recovery from transient failures
	// and avoiding overwhelming the API server.
	webhookRetryDelay = 5 * time.Second

	// webhookMaxAttempts is the maximum number of retry attempts for webhook operations.
	// With retryDelay=5s and maxAttempts=10, total retry time is ~50 seconds.
	webhookMaxAttempts = 10
)

var (
	scheme                    = runtime.NewScheme()
	setupLog                  = ctrl.Log.WithName("setup")
	discoveryConfigController controller.Controller

	ControllerError = "unable to create controller"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(addonv1alpha1.AddToScheme(scheme))
	utilruntime.Must(apixv1.AddToScheme(scheme))
	utilruntime.Must(clusterapiv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(configv1.AddToScheme(scheme))
	utilruntime.Must(discoveryv1.AddToScheme(scheme))
	utilruntime.Must(agentv1.SchemeBuilder.AddToScheme(scheme))
	utilruntime.Must(klusterletconfigv1alpha1.AddToScheme(scheme))
	utilruntime.Must(clusterapiv1beta1.AddToScheme(scheme))
	utilruntime.Must(clusterapiv1beta2.AddToScheme(scheme))

	utilruntime.Must(apiextv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var leaseDuration time.Duration
	var renewDeadline time.Duration
	var retryPeriod time.Duration
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.DurationVar(&leaseDuration, "leader-election-lease-duration", 137*time.Second, ""+
		"The duration that non-leader candidates will wait after observing a leadership "+
		"renewal until attempting to acquire leadership of a led but unrenewed leader "+
		"slot. This is effectively the maximum duration that a leader can be stopped "+
		"before it is replaced by another candidate. This is only applicable if leader "+
		"election is enabled.")
	flag.DurationVar(&renewDeadline, "leader-election-renew-deadline", 107*time.Second, ""+
		"The interval between attempts by the acting master to renew a leadership slot "+
		"before it stops leading. This must be less than or equal to the lease duration. "+
		"This is only applicable if leader election is enabled.")
	flag.DurationVar(&retryPeriod, "leader-election-retry-period", 26*time.Second, ""+
		"The duration the clients should wait between attempting acquisition and renewal "+
		"of a leadership. This is only applicable if leader election is enabled.")
	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.ISO8601TimeEncoder,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	setupLog.Info(fmt.Sprintf("Go Version: %s", goruntime.Version()))
	setupLog.Info(fmt.Sprintf("Go OS/Arch: %s/%s", goruntime.GOOS, goruntime.GOARCH))
	ctrl.Log.WithName("Discovery Operator version").Info(fmt.Sprintf("%#v", version.Get()))

	// Create uncached client early for TLS profile fetching and other setup tasks
	ctx := context.Background()
	uncachedClient, err := client.New(ctrl.GetConfigOrDie(), client.Options{
		Scheme: scheme,
	})
	if err != nil {
		setupLog.Error(err, "unable to create uncached client")
		os.Exit(1)
	}

	// Resolve groups only when the effective OpenShift feature-gate state is known.
	tlsGroupPreferencesEnabled, gateErr := ocm.GetTLSGroupPreferencesEnabled(ctx, uncachedClient)
	if gateErr != nil {
		setupLog.Info("unable to determine TLSGroupPreferences state; using Go TLS group defaults", "error", gateErr)
	} else if !tlsGroupPreferencesEnabled {
		setupLog.Info("TLSGroupPreferences is disabled; using Go TLS group defaults")
	}

	// Read the TLS profile independently so a profile read failure preserves the
	// existing Intermediate TLS version and cipher fallback.
	tlsProfile, profileSelected, profileErr := ocm.GetAPIServerTLSProfile(ctx, uncachedClient)
	profileAvailable := profileErr == nil && tlsProfile != nil
	if !profileAvailable {
		setupLog.Error(profileErr, "unable to get APIServer TLS profile, using Intermediate TLS version and cipher defaults with Go TLS group defaults")
		tlsProfile = ocm.DefaultAPIServerTLSProfile()
	}

	minTLSVersion := ocm.ConvertTLSVersion(tlsProfile.MinTLSVersion)
	cipherSuites := ocm.ConvertCipherSuites(tlsProfile.Ciphers)
	fipsEnabled := fips140.Enabled()
	tlsGroups := ocm.TLSGroupsForWebhook(tlsProfile, profileSelected, profileAvailable, tlsGroupPreferencesEnabled)
	curvePreferences, err := ocm.ConvertTLSGroups(tlsGroups, fipsEnabled)
	if err != nil {
		setupLog.Error(err, "unable to configure webhook TLS groups", "fipsEnabled", fipsEnabled, "configuredGroupCount", len(tlsGroups))
		os.Exit(1)
	}
	setupLog.Info("Configuring webhook server TLS", "minTLSVersion", tlsProfile.MinTLSVersion, "numericValue", minTLSVersion, "cipherCount", len(cipherSuites), "groupCount", len(curvePreferences), "fipsEnabled", fipsEnabled)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port: 9443,
			TLSOpts: []func(*tls.Config){func(config *tls.Config) {
				config.MinVersion = minTLSVersion
				// An omitted or unavailable groups field preserves Go's defaults.
				if len(curvePreferences) > 0 {
					config.CurvePreferences = curvePreferences
				}
				// Only set CipherSuites for TLS ≤ 1.2
				// TLS 1.3 cipher suites are managed automatically by Go
				if minTLSVersion < tls.VersionTLS13 && len(cipherSuites) > 0 {
					config.CipherSuites = cipherSuites
				}
			}},
		}),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "744aebb6.open-cluster-management.io",
		LeaseDuration:          &leaseDuration,
		RenewDeadline:          &renewDeadline,
		RetryPeriod:            &retryPeriod,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	events := make(chan event.GenericEvent)

	discoveryConfigReconciler := &controllers.DiscoveryConfigReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}
	discoveryConfigController, err = discoveryConfigReconciler.SetupWithManager(mgr)
	if err != nil {
		setupLog.Error(err, ControllerError, "controller", "DiscoveryConfig")
		os.Exit(1)
	}

	if err = (&controllers.DiscoveredClusterReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, ControllerError, "controller", "DiscoveredCluster")
		os.Exit(1)
	}

	if err = (&controllers.ManagedClusterReconciler{
		Client:  mgr.GetClient(),
		Scheme:  mgr.GetScheme(),
		Trigger: events,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, ControllerError, "controller", "ManagedCluster")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		// https://book.kubebuilder.io/cronjob-tutorial/running.html#running-webhooks-locally
		// https://book.kubebuilder.io/multiversion-tutorial/webhooks.html#and-maingo
		if err = ensureWebhooks(uncachedClient); err != nil {
			setupLog.Error(err, "unable to ensure webhook", "webhook", "DiscoveredCluster")
			os.Exit(1)
		}

		if err = (&discoveryv1.DiscoveredCluster{}).SetupWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "DiscoveredCluster")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	go addDiscoverySecretWatch(context.Background(), mgr, uncachedClient)

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func ensureWebhooks(k8sClient client.Client) error {
	ctx := context.Background()

	deploymentNamespace, ok := os.LookupEnv("POD_NAMESPACE")
	if !ok {
		setupLog.Info("Failing due to being unable to locate webhook service namespace")
		os.Exit(1)
	}
	validatingWebhook := discoveryv1.ValidatingWebhook(deploymentNamespace)

	for i := 0; i < webhookMaxAttempts; i++ {
		setupLog.Info("Applying ValidatingWebhookConfiguration")

		// Get reference to DiscoveredCluster CRD to set as owner of the webhook
		// This way if the CRD is deleted the webhook will be removed with it
		crdKey := types.NamespacedName{Name: crdName}
		owner := &apixv1.CustomResourceDefinition{}
		if err := k8sClient.Get(context.Background(), crdKey, owner); err != nil {
			setupLog.Error(err, "Failed to get DiscoveredCluster CRD")
			time.Sleep(webhookRetryDelay)
			continue
		}
		validatingWebhook.SetOwnerReferences([]metav1.OwnerReference{
			{
				APIVersion: "apiextensions.k8s.io/v1",
				Kind:       "CustomResourceDefinition",
				Name:       owner.Name,
				UID:        owner.UID,
			},
		})

		existingWebhook := &admissionregistration.ValidatingWebhookConfiguration{}
		existingWebhook.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "admissionregistration.k8s.io",
			Version: "v1",
			Kind:    "ValidatingWebhookConfiguration",
		})
		err := k8sClient.Get(ctx, types.NamespacedName{Name: validatingWebhook.GetName()}, existingWebhook)
		if err != nil && errors.IsNotFound(err) {
			// Webhook not found. Create and return
			err = k8sClient.Create(ctx, validatingWebhook)
			if err != nil {
				setupLog.Error(err, "Error creating validatingwebhookconfiguration")
				time.Sleep(webhookRetryDelay)
				continue
			}
			return nil

		} else if err != nil {
			setupLog.Error(err, "Error getting validatingwebhookconfiguration")
			time.Sleep(webhookRetryDelay)
			continue

		} else if err == nil {
			// Webhook already exists. Update and return
			setupLog.Info("Updating existing validatingwebhookconfiguration")
			existingWebhook.Webhooks = validatingWebhook.Webhooks
			err = k8sClient.Update(ctx, existingWebhook)
			if err != nil {
				setupLog.Error(err, "Error updating validatingwebhookconfiguration")
				time.Sleep(webhookRetryDelay)
				continue
			}
			return nil
		}
	}
	return fmt.Errorf("unable to ensure validatingwebhook exists in allotted time")
}

func addDiscoverySecretWatch(ctx context.Context, mgr ctrl.Manager, uncachedClient client.Client) {
	for {
		// Fetch the list of DiscoveryConfig resources
		discoveryConfigList := &discoveryv1.DiscoveryConfigList{}
		err := uncachedClient.List(ctx, discoveryConfigList)

		// We only want to watch secrets in discovery, if a DiscoveryConfig resource was created.
		if err == nil && len(discoveryConfigList.Items) > 0 {
			setupLog.Info("DiscoveryConfig resources found, initializing secret watch", "DiscoveryConfigCount",
				len(discoveryConfigList.Items))

			// Set up an event handler to watch Secrets across all namespaces, as the Secret may be configured in
			// any namespace.
			err := discoveryConfigController.Watch(source.Kind(mgr.GetCache(), &corev1.Secret{},
				handler.TypedFuncs[*corev1.Secret, reconcile.Request]{
					UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[*corev1.Secret],
						q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
						handleSecretEvent(ctx, e.ObjectNew, uncachedClient, q, "update")
					},

					DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[*corev1.Secret],
						q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
						handleSecretEvent(ctx, e.Object, uncachedClient, q, "delete")
					},
				}))

			if err == nil {
				setupLog.Info("Secret watch successfully added")
				return
			}
		} else if err != nil {
			setupLog.Error(err, "Failed to list DiscoveryConfig resources")
		}

		// If we encounter an error, wait and retry
		setupLog.Info("No DiscoveryConfig resources found, retrying in 30 seconds...")
		time.Sleep(30 * time.Second)
	}
}

func handleSecretEvent(ctx context.Context, secret *corev1.Secret, uncachedClient client.Client,
	q workqueue.TypedRateLimitingInterface[reconcile.Request], action string) {

	// Fetch all DiscoveryConfig resources
	allDiscoveryConfigs := &discoveryv1.DiscoveryConfigList{}
	if err := uncachedClient.List(ctx, allDiscoveryConfigs); err != nil {
		setupLog.Error(err,
			"Failed to retrieve the latest DiscoveryConfig resources for secret change")
		return
	}

	for _, discoveryConfig := range allDiscoveryConfigs.Items {
		if discoveryConfig.GetName() == controllers.DefaultDiscoveryConfigName {
			// NamespacedName for the Credential from DiscoveryConfig
			credential := types.NamespacedName{
				Name:      discoveryConfig.Spec.Credential,
				Namespace: discoveryConfig.GetNamespace(),
			}

			// Compare the secret with the configured credential
			if secret.GetName() == credential.Name && secret.GetNamespace() == credential.Namespace {
				q.Add(
					reconcile.Request{
						NamespacedName: types.NamespacedName{
							Name:      discoveryConfig.Name,
							Namespace: discoveryConfig.Namespace,
						},
					},
				)
				setupLog.Info(fmt.Sprintf("Secret %s matched, triggered reconciliation", action), "Secret",
					secret.GetName(), "DiscoveryConfig", discoveryConfig.GetName(),
					"Namespace", discoveryConfig.GetNamespace())
			}
		}
	}
}
