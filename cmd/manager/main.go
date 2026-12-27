/*
Copyright 2026 Kunal Dadlani.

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
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
	"github.com/Kayd-06/rolloutguard/internal/controller"
	"github.com/Kayd-06/rolloutguard/internal/notify"
	"github.com/Kayd-06/rolloutguard/internal/telemetry"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
	"github.com/Kayd-06/rolloutguard/internal/ui"
	webhookv1alpha1 "github.com/Kayd-06/rolloutguard/internal/webhook/v1alpha1"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(rolloutv1alpha1.AddToScheme(scheme))
	utilruntime.Must(rolloutv1beta1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var secureMetrics bool
	var enableWebhooks bool
	var webhookPort int
	var webhookCertDir string
	var otelEndpoint string
	var otelInsecure bool
	var otelSampleRatio float64
	var maxConcurrentReconciles int
	var uiBindAddress string

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to. Use 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. Ensuring only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", false, "If set, the metrics endpoint is served securely via HTTPS.")
	flag.BoolVar(&enableWebhooks, "enable-webhooks", false, "Enable defaulting and validating admission webhooks.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "The port that the admission webhook server serves on.")
	flag.StringVar(&webhookCertDir, "webhook-cert-dir", "/tmp/k8s-webhook-server/serving-certs",
		"The directory containing TLS certificates (tls.crt and tls.key) for the admission webhook server.")
	flag.StringVar(&otelEndpoint, "otel-endpoint", "",
		"OTLP/HTTP collector endpoint for OpenTelemetry traces (host:port or http(s)://host:port, e.g. http://otel-collector:4318). "+
			"Empty disables tracing. Falls back to OTEL_EXPORTER_OTLP_ENDPOINT when unset.")
	flag.BoolVar(&otelInsecure, "otel-insecure", false, "Export OpenTelemetry traces over plain HTTP instead of TLS.")
	flag.Float64Var(&otelSampleRatio, "otel-sample-ratio", 1.0, "Fraction of root traces to sample, between 0 and 1.")
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 4,
		"Maximum number of CanaryRollouts reconciled concurrently.")
	flag.StringVar(&uiBindAddress, "ui-bind-address", "",
		"The address the embedded read-only live web dashboard binds to (for example :8090). Empty or 0 disables the dashboard.")

	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if maxConcurrentReconciles < 1 {
		setupLog.Error(nil, "--max-concurrent-reconciles must be at least 1", "value", maxConcurrentReconciles)
		os.Exit(1)
	}
	if strings.TrimSpace(otelEndpoint) == "" {
		otelEndpoint = os.Getenv(telemetry.EnvEndpoint)
	}
	shutdownTracing, err := telemetry.Setup(context.Background(), telemetry.Config{
		Endpoint:    otelEndpoint,
		Insecure:    otelInsecure,
		SampleRatio: otelSampleRatio,
		ServiceName: telemetry.DefaultServiceName,
	})
	if err != nil {
		setupLog.Error(err, "unable to set up OpenTelemetry tracing")
		os.Exit(1)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			setupLog.Error(err, "failed to shut down OpenTelemetry tracing")
		}
	}()

	mgrOpts := ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			SecureServing: secureMetrics,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "rolloutguard.rollout.kayd.dev",
	}
	if enableWebhooks {
		mgrOpts.WebhookServer = webhook.NewServer(webhook.Options{
			Port:    webhookPort,
			CertDir: webhookCertDir,
		})
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	dispatcher := notify.NewDispatcher(mgr.GetAPIReader(), notify.Options{})
	if err := mgr.Add(dispatcher); err != nil {
		setupLog.Error(err, "unable to add webhook notification dispatcher")
		os.Exit(1)
	}

	if err = (&controller.CanaryRolloutReconciler{
		Client:                  mgr.GetClient(),
		Notifier:                dispatcher,
		Scheme:                  mgr.GetScheme(),
		Recorder:                mgr.GetEventRecorder("rolloutguard-controller"),
		Router:                  traffic.NewHybridRouter(mgr.GetClient(), controller.NewReplicaTrafficRouter(mgr.GetClient())),
		Analyzer:                analysis.NewTemplateAnalyzer(mgr.GetClient()),
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "CanaryRollout")
		os.Exit(1)
	}

	if enableWebhooks {
		if err = webhookv1alpha1.SetupCanaryRolloutWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "CanaryRollout")
			os.Exit(1)
		}
		if err = webhookv1alpha1.SetupMetricTemplateWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "MetricTemplate")
			os.Exit(1)
		}

		// Register the CRD conversion webhook (/convert) for hub-and-spoke conversion between
		// v1alpha1 (spoke) and v1beta1 (storage/hub). It is only used when the CRDs are patched
		// to spec.conversion.strategy=Webhook (see config/crd/patches).
		for _, hub := range []client.Object{&rolloutv1beta1.CanaryRollout{}, &rolloutv1beta1.MetricTemplate{}} {
			if err = ctrl.NewWebhookManagedBy(mgr, hub).Complete(); err != nil {
				setupLog.Error(err, "unable to register conversion webhook", "kind", fmt.Sprintf("%T", hub))
				os.Exit(1)
			}
		}
	}

	uiEnabled := uiBindAddress != "" && uiBindAddress != "0"
	if uiEnabled {
		uiServer, err := ui.NewServer(mgr.GetClient(), ui.Options{BindAddress: uiBindAddress})
		if err != nil {
			setupLog.Error(err, "unable to create web dashboard server")
			os.Exit(1)
		}
		if err := mgr.Add(uiServer); err != nil {
			setupLog.Error(err, "unable to add web dashboard server to manager")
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

	setupLog.Info("starting RolloutGuard manager", "webhooksEnabled", enableWebhooks, "leaderElection", enableLeaderElection,
		"maxConcurrentReconciles", maxConcurrentReconciles, "tracingEnabled", strings.TrimSpace(otelEndpoint) != "",
		"uiEnabled", uiEnabled, "uiBindAddress", uiBindAddress)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
