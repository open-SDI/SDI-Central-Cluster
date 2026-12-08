/*
Copyright 2024 KETI.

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
	"flag"
	"net/http"
	"os"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/controllers"
	"github.com/keti-lab/male-operator/internal/override"
	webhookhandler "github.com/keti-lab/male-operator/internal/webhook"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(malev1alpha1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var webhookPort int
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "The port the webhook server binds to.")
	// Deployment latency (10-21 review patch): the controller-runtime default (QPS 20, burst 30) queues
	// the calls of many workloads submitted at once; all controllers share this one limiter.
	var kubeAPIQPS float64
	var kubeAPIBurst, workloadConcurrency, deviceTierConcurrency int
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", 200, "QPS of the client to the API server.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", 400, "Burst of the client to the API server.")
	// 1 = 지금까지와 같음(한 번에 하나). 늘리면 동시에 여러 워크로드를 처리.
	flag.IntVar(&workloadConcurrency, "maleworkload-concurrency", 1, "MaxConcurrentReconciles of the MaleWorkload controller.")
	flag.IntVar(&deviceTierConcurrency, "devicetier-concurrency", 1, "MaxConcurrentReconciles of the device-tier controller.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS = float32(kubeAPIQPS)
	restConfig.Burst = kubeAPIBurst
	setupLog.Info("API client rate limit", "qps", restConfig.QPS, "burst", restConfig.Burst)

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme: scheme,
		// ResourceBinding/OverridePolicy are read as unstructured (no Karmada Go types);
		// serve them from the informer cache like typed objects.
		Client: client.Options{Cache: &client.CacheOptions{Unstructured: true}},
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port: webhookPort,
		}),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "male-operator.keti.dev",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Setup override components
	configMapReader := override.NewConfigMapReader(mgr.GetClient())
	webhookCache := override.NewWebhookOverrideCache()

	// Setup controllers
	if err = (&controllers.MalePolicyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MalePolicy")
		os.Exit(1)
	}

	if err = (&controllers.MaleWorkloadReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		ConfigMapReader:         configMapReader,
		WebhookCache:            webhookCache,
		MaxConcurrentReconciles: workloadConcurrency,
		Recorder:                mgr.GetEventRecorderFor("male-operator"), // IF-5 회신 Event
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MaleWorkload")
		os.Exit(1)
	}

	if err = (&controllers.DeviceTierReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: deviceTierConcurrency,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DeviceTier")
		os.Exit(1)
	}

	// Setup webhooks
	if err = (&malev1alpha1.MalePolicy{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "MalePolicy")
		os.Exit(1)
	}

	if err = (&malev1alpha1.MaleWorkload{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "MaleWorkload")
		os.Exit(1)
	}

	// Setup Pod mutating webhook
	podMutator := webhookhandler.NewPodMutator(mgr.GetClient())
	mgr.GetWebhookServer().Register("/mutate-pods", &webhook.Admission{Handler: podMutator})

	// Setup override HTTP handler
	overrideHandler := webhookhandler.NewOverrideHandler(webhookCache)
	mgr.GetWebhookServer().Register("/override", http.HandlerFunc(overrideHandler.HandleOverride))
	overrideHandler.StartCleanup(5*time.Minute, ctrl.Log.WithName("override-cleanup"))

	// 11-02: 재시작 직후 첫 작업이 처음 읽는 캐시를 미리 만든다(controllers/cache_warm.go)
	if err := mgr.Add(controllers.CacheWarmer(mgr.GetCache())); err != nil {
		setupLog.Error(err, "unable to add cache warmer")
		os.Exit(1)
	}

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	if d := controllers.HoldOPSettleIgnored(); d > 0 { // 11-17: 시간만으로 HC 보류를 풀지 않음
		setupLog.Info("MALE_HOLD_OP_SETTLE_MS is ignored: HC hold is released only after the Work carries the policies", "settle", d.String())
	}
	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
