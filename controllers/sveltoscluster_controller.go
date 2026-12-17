/*
Copyright 2022. projectsveltos.io. All rights reserved.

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

package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Masterminds/semver"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	apiv1 "k8s.io/client-go/tools/clientcmd/api/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	license "github.com/projectsveltos/libsveltos/lib/licenses"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/pullmode"
	"github.com/projectsveltos/libsveltos/lib/sharding"
	"github.com/projectsveltos/sveltoscluster-manager/pkg/scope"
)

const (
	// normalRequeueAfter is how long to wait before checking again to see if the cluster can be moved
	// to ready after or workload features (for instance ingress or reporter) have failed
	normalRequeueAfter = 10 * time.Second

	// deleteRequeueAfter is how long to wait before checking again whether a deleting SveltosCluster's
	// Spec.CleanupGracePeriod has elapsed and its finalizer can be removed.
	deleteRequeueAfter = time.Minute

	// defaultConnectionCheckInterval is how often the connection to a SveltosCluster is verified when
	// Spec.ConnectionCheckInterval is not set.
	defaultConnectionCheckInterval = time.Minute

	// minConnectionCheckInterval is the shortest interval between two connection checks. A smaller
	// Spec.ConnectionCheckInterval is rounded up to it.
	minConnectionCheckInterval = 5 * time.Second

	versionLabel = "projectsveltos.io/k8s-version"

	// Delivery mechanism for a renewed pull-mode kubeconfig (see handlePullModeTokenRequestRenewal):
	// a Secret staged via pullmode.StageResourcesForDeployment, matching exactly what sveltosctl's
	// "register cluster --pullmode --token" applies to the managed cluster at registration time.
	// Its namespace is r.SveltosNamespace (this reconciler's own namespace, read from the NAMESPACE
	// env var), not a hardcoded literal: by convention every Sveltos component, on both the
	// management and the managed cluster, is deployed into the same namespace name (see
	// classifier's getSveltosNamespace/deploySveltosApplierResources for the same pattern), which
	// need not be "projectsveltos".
	//nolint: gosec // not a credential, just a Secret name suffix
	pullModeKubeconfigSecretNamePostfix = "-sveltos-kubeconfig"
	pullModeKubeconfigSecretKey         = "kubeconfig"
	pullModeKubeconfigResourceKey       = "kubeconfig-secret"

	// pullModeManagementClusterURLConfigMapKey and pullModeManagementClusterCAConfigMapKey are
	// the keys, in the ConfigMap sveltosctl creates at registration time (named after the
	// SveltosCluster, in its namespace), holding the management cluster's externally reachable
	// API server address and the CA data that validates it. See
	// getPullModeManagementClusterEndpoint. The CA is not necessarily the same as
	// sveltoscluster-manager's own in-cluster one: on some providers (observed on Civo) the
	// externally reachable endpoint is fronted by a load balancer presenting a certificate from
	// a different CA than the in-cluster one.
	pullModeManagementClusterURLConfigMapKey = "server"
	pullModeManagementClusterCAConfigMapKey  = "ca.crt"

	// pullModeManagementClusterTLSServerNameConfigMapKey is an optional key in the same
	// ConfigMap, holding the name the management cluster's API server certificate must be
	// verified against (the kubeconfig's tls-server-name field). It is needed when the
	// externally reachable endpoint is a proxy/load balancer passing the TLS connection
	// through to an API server whose certificate does not carry the endpoint's hostname as a
	// SAN. When the key is absent or empty, the renewed kubeconfig has no tls-server-name,
	// exactly as before.
	pullModeManagementClusterTLSServerNameConfigMapKey = "tls-server-name"
)

// SveltosClusterReconciler reconciles a SveltosCluster object
type SveltosClusterReconciler struct {
	client.Client
	rest.Config
	Scheme               *runtime.Scheme
	ConcurrentReconciles int
	ShardKey             string // when set, only clusters matching the ShardKey will be reconciled
	SveltosNamespace     string // namespace holding the sveltos-license Secret
	// EventRecorder is used to record events on SveltosCluster instances. No event is recorded when nil.
	EventRecorder events.EventRecorder
}

type matchStatus struct {
	Matching bool   `json:"matching"`
	Message  string `json:"message"`
}

type checkStatus struct {
	Pass    bool   `json:"pass"`
	Message string `json:"message"`
}

//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=sveltosclusters,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=sveltosclusters/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;update
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=create;update;patch
//+kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=debuggingconfigurations,verbs=get;list;watch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=configurationgroups,verbs=get;list;watch;create;delete;update;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=configurationgroups/status,verbs=get;list;watch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=configurationbundles,verbs=get;list;watch;create;delete;update;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=configurationbundles/status,verbs=get;list;watch;update

func (r *SveltosClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the sveltosCluster instance
	sveltosCluster := &libsveltosv1beta1.SveltosCluster{}
	if err := r.Get(ctx, req.NamespacedName, sveltosCluster); err != nil {
		if apierrors.IsNotFound(err) {
			// Without a cleanup grace period there is no finalizer, so the delete
			// event can reach us after the object has already disappeared.
			// Do the same cleanup reconcileDelete does.
			clusterproxy.EvictWorkloadIdentityCache(req.Namespace, req.Name)
			deleteClusterMetrics(string(libsveltosv1beta1.ClusterTypeSveltos), req.Namespace, req.Name, logger)
			return reconcile.Result{}, nil
		}
		logger.Error(err, "Failed to fetch sveltosCluster")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch sveltosCluster %s",
			req.NamespacedName,
		)
	}

	sveltosClusterScope, err := scope.NewSveltosClusterScope(scope.SveltosClusterScopeParams{
		Client:         r.Client,
		Logger:         logger,
		SveltosCluster: sveltosCluster,
		ControllerName: "sveltoscluster",
	})
	if err != nil {
		logger.Error(err, "Failed to create clusterProfileScope")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"unable to create clusterprofile scope for %s",
			req.NamespacedName,
		)
	}

	var isMatch bool
	isMatch, err = r.isClusterAShardMatch(ctx, sveltosCluster, logger)
	if err != nil {
		return reconcile.Result{RequeueAfter: normalRequeueAfter}, nil
	} else if !isMatch {
		// This sveltoscluster pod is not a shard match.
		return reconcile.Result{}, nil
	}

	// Always close the scope when exiting this function so we can persist any ClusterProfile
	// changes.
	defer func() {
		if err := sveltosClusterScope.Close(ctx); err != nil {
			reterr = err
		}
	}()

	// Handle deleted clusterProfile
	if !sveltosCluster.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(sveltosClusterScope, logger), nil
	}

	// Handle non-deleted clusterProfile
	r.reconcileNormal(ctx, sveltosClusterScope)
	// Periodically reconcile. We need to keep evaluating connectivity
	return reconcile.Result{RequeueAfter: getConnectionCheckInterval(sveltosCluster)}, nil
}

// getConnectionCheckInterval returns how long to wait before verifying again the connection to the
// SveltosCluster: Spec.ConnectionCheckInterval, rounded up to minConnectionCheckInterval, or
// defaultConnectionCheckInterval when not set.
func getConnectionCheckInterval(sveltosCluster *libsveltosv1beta1.SveltosCluster) time.Duration {
	if sveltosCluster.Spec.ConnectionCheckInterval == nil {
		return defaultConnectionCheckInterval
	}

	interval := sveltosCluster.Spec.ConnectionCheckInterval.Duration
	if interval < minConnectionCheckInterval {
		return minConnectionCheckInterval
	}

	return interval
}

// reconcileDelete, once Spec.CleanupGracePeriod (if any) has elapsed since
// DeletionTimestamp, evicts this SveltosCluster's cached state and removes the
// finalizer so the object can actually be removed. Until then, the cluster's
// cached connectivity state and metrics are left untouched: it is still
// considered registered for the duration of the grace period.
func (r *SveltosClusterReconciler) reconcileDelete(
	sveltosClusterScope *scope.SveltosClusterScope,
	logger logr.Logger,
) reconcile.Result {

	sveltosCluster := sveltosClusterScope.SveltosCluster

	if !controllerutil.ContainsFinalizer(sveltosCluster, libsveltosv1beta1.SveltosClusterFinalizer) {
		return reconcile.Result{}
	}

	if sveltosCluster.Spec.CleanupGracePeriod != nil {
		deadline := sveltosCluster.DeletionTimestamp.Add(sveltosCluster.Spec.CleanupGracePeriod.Duration)
		if time.Now().Before(deadline) {
			logger.V(logs.LogDebug).Info("cleanupGracePeriod has not elapsed yet, delaying finalizer removal")
			return reconcile.Result{RequeueAfter: deleteRequeueAfter}
		}
	}

	clusterproxy.EvictWorkloadIdentityCache(sveltosCluster.Namespace, sveltosCluster.Name)
	deleteClusterMetrics(string(libsveltosv1beta1.ClusterTypeSveltos), sveltosCluster.Namespace, sveltosCluster.Name, logger)

	controllerutil.RemoveFinalizer(sveltosCluster, libsveltosv1beta1.SveltosClusterFinalizer)
	return reconcile.Result{}
}

func (r *SveltosClusterReconciler) reconcileNormal(
	ctx context.Context,
	sveltosClusterScope *scope.SveltosClusterScope,
) {

	logger := sveltosClusterScope.Logger
	logger.V(logs.LogDebug).Info("Reconciling SveltosCluster")

	// The finalizer only exists to hold a deleting SveltosCluster for Spec.CleanupGracePeriod.
	// Without a grace period deletion stays immediate and must not depend on this controller
	// still running (e.g. Sveltos uninstalled before its SveltosClusters are deleted).
	//
	// Removing it, not just skipping the add, matters for existing installs.
	// Clusters that already got the finalizer (such as mgmt/mgmt) from 1.16.0 (bug: https://github.com/projectsveltos/sveltoscluster-manager/issues/388),
	// lose it on the next normal reconcile, which runs every minute. It also covers someone unsetting cleanupGracePeriod later.
	if sveltosClusterScope.SveltosCluster.Spec.CleanupGracePeriod != nil {
		controllerutil.AddFinalizer(sveltosClusterScope.SveltosCluster, libsveltosv1beta1.SveltosClusterFinalizer)
	} else {
		controllerutil.RemoveFinalizer(sveltosClusterScope.SveltosCluster, libsveltosv1beta1.SveltosClusterFinalizer)
	}

	defer handleAutomaticPauseUnPause(sveltosClusterScope.SveltosCluster, time.Now(), logger)

	if sveltosClusterScope.SveltosCluster.Spec.PullMode {
		r.reconcilePullModeCluster(ctx, sveltosClusterScope, logger)
		return
	}

	// Get managed cluster rest.Config
	config, err := clusterproxy.GetSveltosKubernetesRestConfig(ctx, logger, r.Client,
		sveltosClusterScope.SveltosCluster.Namespace, sveltosClusterScope.SveltosCluster.Name)
	if err != nil {
		errorMessage := err.Error()
		logger.V(logs.LogInfo).Error(err, "failed to get client")
		sveltosClusterScope.SveltosCluster.Status.FailureMessage = &errorMessage
		r.updateConnectionStatus(sveltosClusterScope, logger)
		return
	}

	sveltosClusterScope.SveltosCluster.Status.FailureMessage = nil

	// Use ServerVersion (/version endpoint, no RBAC required) as the connectivity probe.
	currentVersion, err := k8s_utils.GetKubernetesVersion(ctx, config, logger)
	if err != nil {
		errorMessage := err.Error()
		logger.V(logs.LogInfo).Error(err, "failed to get cluster kubernetes version")
		sveltosClusterScope.SveltosCluster.Status.FailureMessage = &errorMessage
	} else {
		// Always renew token if needed
		if r.shouldRenewTokenRequest(sveltosClusterScope, logger) {
			err = r.handleTokenRequestRenewal(ctx, sveltosClusterScope, config)
			if err != nil {
				errorMessage := err.Error()
				sveltosClusterScope.SveltosCluster.Status.FailureMessage = &errorMessage
			}
		}

		err = r.runChecks(ctx, config, sveltosClusterScope.SveltosCluster, logger)
		if err != nil {
			errorMessage := err.Error()
			sveltosClusterScope.SveltosCluster.Status.FailureMessage = &errorMessage
		} else {
			sveltosClusterScope.SveltosCluster.Status.Ready = true
			currentSemVersion, err := semver.NewVersion(currentVersion)
			if err != nil {
				logger.Error(err, "failed to get semver for current version %s", currentVersion)
			} else {
				kubernetesVersion := fmt.Sprintf("v%d.%d.%d", currentSemVersion.Major(), currentSemVersion.Minor(), currentSemVersion.Patch())
				sveltosClusterScope.SetLabel(versionLabel,
					kubernetesVersion)
				updateKubernetesVersionMetric(string(libsveltosv1beta1.ClusterTypeSveltos), sveltosClusterScope.SveltosCluster.Namespace,
					sveltosClusterScope.SveltosCluster.Name, kubernetesVersion, logger)
			}
			sveltosClusterScope.SveltosCluster.Status.Version = currentVersion
			logger.V(logs.LogDebug).Info(fmt.Sprintf("cluster version %s", currentVersion))
		}
	}

	r.updateConnectionStatus(sveltosClusterScope, logger)
	updateClusterConnectionStatusMetric(string(libsveltosv1beta1.ClusterTypeSveltos), sveltosClusterScope.SveltosCluster.Namespace,
		sveltosClusterScope.SveltosCluster.Name, sveltosClusterScope.SveltosCluster.Status.ConnectionStatus, logger)
	updateConnectionFailuresMetric(string(libsveltosv1beta1.ClusterTypeSveltos), sveltosClusterScope.SveltosCluster.Namespace,
		sveltosClusterScope.SveltosCluster.Name, sveltosClusterScope.SveltosCluster.Status.ConnectionFailures, logger)
}

func (r *SveltosClusterReconciler) updateConnectionStatus(sveltosClusterScope *scope.SveltosClusterScope, logger logr.Logger) {
	previousStatus := sveltosClusterScope.SveltosCluster.Status.ConnectionStatus

	if sveltosClusterScope.SveltosCluster.Status.FailureMessage != nil {
		logger.V(logs.LogDebug).Info("increasing connectionFailures")
		sveltosClusterScope.SveltosCluster.Status.ConnectionFailures++
		if sveltosClusterScope.SveltosCluster.Status.ConnectionFailures >= sveltosClusterScope.SveltosCluster.Spec.ConsecutiveFailureThreshold {
			logger.V(logs.LogDebug).Info("connectionFailures is higher than consecutiveFailureThreshold. Set connectionStatus to down")
			sveltosClusterScope.SveltosCluster.Status.ConnectionStatus = libsveltosv1beta1.ConnectionDown
		}
	} else {
		sveltosClusterScope.SveltosCluster.Status.ConnectionStatus = libsveltosv1beta1.ConnectionHealthy
		sveltosClusterScope.SveltosCluster.Status.ConnectionFailures = 0
	}

	r.recordConnectionTransition(sveltosClusterScope.SveltosCluster, previousStatus)
}

// SetupWithManager sets up the controller with the Manager.
func (r *SveltosClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	_, err := ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.SveltosCluster{}).
		WithEventFilter(SveltosClusterPredicates(ctrl.Log)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.ConcurrentReconciles,
		}).
		Build(r)
	return err
}

// isClusterAShardMatch checks if cluster is matching this addon-controller deployment shard.
func (r *SveltosClusterReconciler) isClusterAShardMatch(ctx context.Context,
	sveltosCluster *libsveltosv1beta1.SveltosCluster, logger logr.Logger) (bool, error) {

	cluster, err := clusterproxy.GetCluster(ctx, r.Client, sveltosCluster.Namespace,
		sveltosCluster.Name, libsveltosv1beta1.ClusterTypeSveltos)
	if err != nil {
		// If Cluster does not exist anymore, make it match any shard
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		logger.V(logs.LogDebug).Error(err, "failed to get cluster")
		return false, err
	}

	if !sharding.IsShardAMatch(r.ShardKey, cluster) {
		logger.V(logs.LogDebug).Info("not a shard match")
		return false, nil
	}

	return true, nil
}

func (r *SveltosClusterReconciler) shouldRenewTokenRequest(sveltosClusterScope *scope.SveltosClusterScope,
	logger logr.Logger) bool {

	sveltosCluster := sveltosClusterScope.SveltosCluster
	if sveltosCluster.Spec.TokenRequestRenewalOption == nil {
		return false
	}

	currentTime := time.Now()
	lastRenewal := sveltosCluster.CreationTimestamp
	if sveltosCluster.Status.LastReconciledTokenRequestAt != "" {
		parsedTime, err := time.Parse(time.RFC3339, sveltosCluster.Status.LastReconciledTokenRequestAt)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to parse LastReconciledTokenRequestAt. Using CreationTimestamep")
		} else {
			lastRenewal = metav1.Time{Time: parsedTime}
		}
	}

	renewalInterval := sveltosCluster.Spec.TokenRequestRenewalOption.RenewTokenRequestInterval.Seconds()
	// Calculate the time 10 minutes before the renewal interval
	const tenMinutes = 10 * 60
	var renewalThreshold time.Duration
	if renewalInterval > tenMinutes {
		renewalThreshold = time.Duration(renewalInterval-tenMinutes) * time.Second
	} else {
		renewalThreshold = time.Duration(renewalInterval) * time.Second
	}

	// Calculate how much time has passed since lastRenewal
	elapsed := currentTime.Sub(lastRenewal.Time)
	return elapsed.Seconds() > renewalThreshold.Seconds()
}

// getEffectiveTokenDuration returns the token duration to use when requesting a ServiceAccount token.
// If TokenDuration is explicitly set, it is used. Otherwise, the fallback is RenewTokenRequestInterval.
// This ensures a default behavior even when TokenDuration is omitted.
func (r *SveltosClusterReconciler) getEffectiveTokenDurationInSecond(
	opt *libsveltosv1beta1.TokenRequestRenewalOption) float64 {

	if opt.TokenDuration.Duration == 0 {
		// Minimum duration for a TokenRequest is 10 minutes. SveltosCluster reconciler always set the expiration to be
		// sveltosCluster.Spec.TokenRequestRenewalOption.RenewTokenRequestInterval plus 30 minutes. That will also allow
		// reconciler to renew it again before it current tokenRequest expires
		const secondsToAddToTokenRequest = 30 * 60 // 30 minutes
		saExpirationInSecond := opt.RenewTokenRequestInterval.Seconds()
		saExpirationInSecond += float64(secondsToAddToTokenRequest)
		return saExpirationInSecond
	}
	return opt.TokenDuration.Seconds()
}

func (r *SveltosClusterReconciler) handleTokenRequestRenewal(ctx context.Context,
	sveltosClusterScope *scope.SveltosClusterScope, remoteConfig *rest.Config) error {

	sveltosCluster := sveltosClusterScope.SveltosCluster

	if sveltosCluster.Spec.TokenRequestRenewalOption != nil {
		logger := sveltosClusterScope.Logger

		saExpirationInSecond := r.getEffectiveTokenDurationInSecond(sveltosCluster.Spec.TokenRequestRenewalOption)

		data, err := clusterproxy.GetSveltosSecretData(ctx, logger, r.Client,
			sveltosCluster.Namespace, sveltosCluster.Name)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get Secret with Kubeconfig")
			return err
		}

		config := &apiv1.Config{}
		err = yaml.Unmarshal(data, config)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to unmarshal kubeconfig")
			return err
		}

		saNamespace, saName, err := r.getServiceAccountDetails(ctx, sveltosCluster, remoteConfig, logger)
		if err != nil {
			return err
		}

		for i := range config.Contexts {
			if saName == "" {
				cc := &config.Contexts[i]
				saNamespace = cc.Context.Namespace
				saName = cc.Context.AuthInfo
			}

			if saNamespace == "" || saName == "" {
				continue
			}

			tokenRequest, err := r.getServiceAccountTokenRequest(ctx, remoteConfig, saNamespace, saName, saExpirationInSecond, logger)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "failed to get tokenRequest")
				continue
			}

			sveltosCluster.Spec.TokenRequestRenewalOption.RenewTokenRequestInterval =
				r.adjustTokenRequestRenewalOption(sveltosCluster.Spec.TokenRequestRenewalOption, tokenRequest, logger)

			logger.V(logs.LogDebug).Info("Get Kubeconfig from TokenRequest")
			key := r.getKubeconfigKey(sveltosCluster)
			// push mode: no tls-server-name is carried (see handlePullModeTokenRequestRenewal)
			data := r.getKubeconfigFromToken(saNamespace, saName, tokenRequest.Token, "", remoteConfig)
			err = clusterproxy.UpdateSveltosSecretData(ctx, logger, r.Client, sveltosCluster.Namespace, sveltosCluster.Name, data, key)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "failed to update SveltosCluster's Secret")
				continue
			}

			// Only update the Spec if the key actually changed.
			// This prevents unnecessary API calls and GitOps drift.
			if sveltosCluster.Spec.KubeconfigKeyName != key {
				sveltosCluster.Spec.KubeconfigKeyName = key
			}
			sveltosCluster.Status.LastReconciledTokenRequestAt = time.Now().Format(time.RFC3339)
		}
	}

	return nil
}

// getKubeconfigKey returns the Secret key name to use when storing a renewed kubeconfig.
// If Spec.TokenRequestRenewalOption.KubeconfigKeyName is set, it returns that value,
// allowing for in-place updates (useful in GitOps scenarios).
// Otherwise, it returns the default "re-kubeconfig" to maintain backward compatibility.
func (r *SveltosClusterReconciler) getKubeconfigKey(sveltosCluster *libsveltosv1beta1.SveltosCluster) string {
	if sveltosCluster.Spec.TokenRequestRenewalOption != nil &&
		sveltosCluster.Spec.TokenRequestRenewalOption.KubeconfigKeyName != nil &&
		*sveltosCluster.Spec.TokenRequestRenewalOption.KubeconfigKeyName != "" {

		return *sveltosCluster.Spec.TokenRequestRenewalOption.KubeconfigKeyName
	}
	return "re-kubeconfig"
}

// getServiceAccountTokenRequest returns token for a serviceaccount
func (r *SveltosClusterReconciler) getServiceAccountTokenRequest(ctx context.Context, remoteConfig *rest.Config,
	serviceAccountNamespace, serviceAccountName string, saExpirationInSecond float64, logger logr.Logger,
) (*authenticationv1.TokenRequestStatus, error) {

	expiration := int64(saExpirationInSecond)

	treq := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &expiration,
		},
	}

	clientset, err := kubernetes.NewForConfig(remoteConfig)
	if err != nil {
		return nil, err
	}

	logger.V(logs.LogDebug).Info(
		fmt.Sprintf("Create Token for ServiceAccount %s/%s", serviceAccountNamespace, serviceAccountName))
	var tokenRequest *authenticationv1.TokenRequest
	tokenRequest, err = clientset.CoreV1().ServiceAccounts(serviceAccountNamespace).
		CreateToken(ctx, serviceAccountName, treq, metav1.CreateOptions{})
	if err != nil {
		logger.V(logs.LogDebug).Error(err,
			fmt.Sprintf("Failed to create token for ServiceAccount %s/%s",
				serviceAccountNamespace, serviceAccountName))
		return nil, err
	}

	return &tokenRequest.Status, nil
}

func (r *SveltosClusterReconciler) getTokenExpiration(jwt string) (time.Time, error) {
	parts := strings.Split(jwt, ".")
	//nolint: mnd // expected format
	if len(parts) != 3 {
		return time.Time{}, fmt.Errorf("invalid JWT format")
	}

	payloadBase64 := parts[1]
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadBase64)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to decode payload: %w", err)
	}

	var payload map[string]interface{}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return time.Time{}, fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	exp, ok := payload["exp"].(float64)
	if !ok {
		return time.Time{}, fmt.Errorf("expiration time not found in payload")
	}

	expirationTime := time.Unix(int64(exp), 0)
	return expirationTime, nil
}

// getKubeconfigFromToken returns Kubeconfig to access management cluster from token.
// tlsServerName, when not empty, is written as the cluster's tls-server-name; when empty the
// field is omitted.
func (r *SveltosClusterReconciler) getKubeconfigFromToken(namespace, serviceAccountName, token,
	tlsServerName string, remoteConfig *rest.Config) string {

	template := `apiVersion: v1
kind: Config
clusters:
- name: local
  cluster:
%s
users:
- name: %s
  user:
    token: %s
contexts:
- name: sveltos-context
  context:
    cluster: local
    namespace: %s
    user: %s
current-context: sveltos-context`

	clusterFields := fmt.Sprintf("    server: %s\n    certificate-authority-data: %q",
		remoteConfig.Host, base64.StdEncoding.EncodeToString(remoteConfig.CAData))
	if tlsServerName != "" {
		clusterFields = fmt.Sprintf("    tls-server-name: %s\n%s", tlsServerName, clusterFields)
	}

	data := fmt.Sprintf(template, clusterFields, serviceAccountName, token, namespace, serviceAccountName)

	return data
}

func handleAutomaticPauseUnPause(sveltosCluster *libsveltosv1beta1.SveltosCluster,
	currentTime time.Time, logger logr.Logger) {

	currentTime = currentTime.UTC()

	if sveltosCluster.Spec.ActiveWindow == nil {
		sveltosCluster.Status.NextUnpause = nil
		sveltosCluster.Status.NextPause = nil
		return
	}

	// Calculate the hash of the current spec.ActiveWindow
	currentHashBytes := calculateActiveWindowHash(sveltosCluster.Spec.ActiveWindow)

	forceRecalculate := false
	if !bytes.Equal(sveltosCluster.Status.ActiveWindowHash, currentHashBytes) {
		logger.V(logs.LogInfo).Info(
			"ActiveWindow spec changed (hash mismatch). Forcing NextPause/NextUnpause recalculation.")
		// Reset status times to force them to be recalculated below
		sveltosCluster.Status.NextUnpause = nil
		sveltosCluster.Status.NextPause = nil
		forceRecalculate = true
	}

	if sveltosCluster.Status.NextPause != nil && sveltosCluster.Status.NextUnpause != nil {
		if currentTime.After(sveltosCluster.Status.NextUnpause.Time) &&
			currentTime.Before(sveltosCluster.Status.NextPause.Time) {

			sveltosCluster.Spec.Paused = false
			return
		} else if currentTime.Before(sveltosCluster.Status.NextUnpause.Time) {
			sveltosCluster.Spec.Paused = true
			return
		} else if currentTime.After(sveltosCluster.Status.NextPause.Time) {
			sveltosCluster.Spec.Paused = true
			// Execution continues to recalculate the next window since the current window has passed.
		} else if currentTime.Before(sveltosCluster.Status.NextPause.Time) {
			// This path is reached when currentTime is between NextUnpause and NextPause (i.e., paused)
			// and NextUnpause has already passed. The original code returned here.
			// If we are currently *in* the unpaused window, the first `if` handled it.
			// If `forceRecalculate` is false, and we are not past the window, we can return.
			if !forceRecalculate {
				return
			}
		}
	} else {
		sveltosCluster.Spec.Paused = true
	}

	if err := recalculateNextUnpause(sveltosCluster, currentTime, logger); err != nil {
		// Since the error is logged inside the helper, we just return here.
		return
	}

	if err := recalculateNextPause(sveltosCluster, currentTime, logger); err != nil {
		return
	}

	// --- Update the Hash field on successful calculation ---
	if sveltosCluster.Status.NextUnpause != nil && sveltosCluster.Status.NextPause != nil {
		sveltosCluster.Status.ActiveWindowHash = currentHashBytes
	}
}

func recalculateNextUnpause(sveltosCluster *libsveltosv1beta1.SveltosCluster,
	currentTime time.Time, logger logr.Logger) error {

	// Recalculate NextUnpause if it's nil (i.e., forced or first run) OR the current time
	// has passed the previously calculated NextUnpause time.
	if sveltosCluster.Status.NextUnpause == nil || currentTime.After(sveltosCluster.Status.NextUnpause.Time) {
		lastRunTime := sveltosCluster.CreationTimestamp
		// Ensure lastRunTime is derived from the *current* NextUnpause if it exists
		if sveltosCluster.Status.NextUnpause != nil {
			// Use the time stored in status for calculation base
			lastRunTime = metav1.Time{Time: sveltosCluster.Status.NextUnpause.UTC()}
		}

		nextFromTime, err := getNextScheduleTime(sveltosCluster.Spec.ActiveWindow.From, &lastRunTime, currentTime)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get next from time")
			return err
		}

		// Store the calculated time explicitly in UTC
		sveltosCluster.Status.NextUnpause = &metav1.Time{Time: nextFromTime.UTC()}
	}

	return nil
}

func recalculateNextPause(sveltosCluster *libsveltosv1beta1.SveltosCluster,
	currentTime time.Time, logger logr.Logger) error {

	// Recalculate NextPause if it's nil (i.e., forced or first run) OR the current time
	// has passed the previously calculated NextPause time.
	if sveltosCluster.Status.NextPause == nil || currentTime.After(sveltosCluster.Status.NextPause.Time) {
		lastRunTime := sveltosCluster.CreationTimestamp
		// Ensure lastRunTime is derived from the *current* NextPause if it exists
		if sveltosCluster.Status.NextPause != nil {
			// Use the time stored in status for calculation base
			lastRunTime = metav1.Time{Time: sveltosCluster.Status.NextPause.UTC()}
		}

		nextToTime, err := getNextScheduleTime(sveltosCluster.Spec.ActiveWindow.To, &lastRunTime, currentTime)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get next to time")
			return err
		}

		// Store the calculated time explicitly in UTC
		sveltosCluster.Status.NextPause = &metav1.Time{Time: nextToTime.UTC()}
	}

	return nil
}

// getNextScheduleTime gets the time of next schedule after last scheduled and before now
func getNextScheduleTime(schedule string, lastRunTime *metav1.Time, now time.Time) (*time.Time, error) {
	sched, err := cron.ParseStandard(schedule)
	if err != nil {
		return nil, fmt.Errorf("unparseable schedule %q: %w", schedule, err)
	}

	if lastRunTime == nil {
		return nil, fmt.Errorf("last run time must be specified")
	}

	starts := 0
	for t := sched.Next(lastRunTime.Time); t.Before(now); t = sched.Next(t) {
		const maxNumberOfFailures = 100
		starts++
		if starts > maxNumberOfFailures {
			return nil,
				fmt.Errorf("too many missed start times (> %d). Set or check clock skew",
					maxNumberOfFailures)
		}
	}

	next := sched.Next(now)
	return &next, nil
}

func (r *SveltosClusterReconciler) adjustTokenRequestRenewalOption(
	tokenRequestRenewalOption *libsveltosv1beta1.TokenRequestRenewalOption,
	tokenRequest *authenticationv1.TokenRequestStatus, logger logr.Logger) metav1.Duration {

	jwt := tokenRequest.Token

	expirationTime, err := r.getTokenExpiration(jwt)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get token expiration")
		return tokenRequestRenewalOption.RenewTokenRequestInterval
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("token expires at: %v\n", expirationTime))

	// Compare the token's actual remaining lifetime (as of now) against what we actually asked
	// it to be valid for (TokenDuration, or RenewTokenRequestInterval if TokenDuration wasn't
	// set), not the renewal cadence itself: TokenDuration is deliberately meant to exceed
	// RenewTokenRequestInterval, as a buffer, so comparing against the interval directly would
	// treat that buffer as an unexpected shortfall.
	//
	// actualLifetime and requestedDuration must both be measured relative to the same instant
	// (now), not by re-adding time.Now() to requestedDuration and comparing that against
	// expirationTime (which was fixed earlier, at token-issuance time): any processing delay
	// between issuing the TokenRequest and this check would then make even a fully honored
	// request look shorter than expected. tolerance absorbs the (normally small) remainder of
	// that gap.
	requestedDuration := time.Duration(r.getEffectiveTokenDurationInSecond(tokenRequestRenewalOption)) * time.Second
	actualLifetime := time.Until(expirationTime)

	const tolerance = 5 * time.Second
	if actualLifetime < requestedDuration-tolerance {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("Token expiration is shorter than expected. Requested: %v, Actual: %v",
				requestedDuration, actualLifetime))
		return metav1.Duration{Duration: actualLifetime}
	}

	return tokenRequestRenewalOption.RenewTokenRequestInterval
}

func (r *SveltosClusterReconciler) runChecks(ctx context.Context, remotConfig *rest.Config,
	sveltosCluster *libsveltosv1beta1.SveltosCluster, logger logr.Logger) error {

	if !sveltosCluster.Status.Ready {
		// Run ReadinessChecks
		return runChecks(ctx, remotConfig, sveltosCluster.Spec.ReadinessChecks, logger)
	}

	// Run LivenessChecks
	return runChecks(ctx, remotConfig, sveltosCluster.Spec.LivenessChecks, logger)
}

func (r *SveltosClusterReconciler) reconcilePullModeCluster(
	ctx context.Context, sveltosClusterScope *scope.SveltosClusterScope, logger logr.Logger,
) {

	cluster := sveltosClusterScope.SveltosCluster

	// Cleared here and re-set below only if something currently fails, so a resolved issue
	// (renewal or heartbeat) does not stick around past the reconcile that fixed it. Mirrors
	// the equivalent clear in reconcileNormal's push-mode path.
	cluster.Status.FailureMessage = nil

	// Relay the license so sveltos-applier (which cannot reach the sveltos-license Secret
	// directly) can independently verify it. Runs regardless of agent connectivity, so a
	// license change is visible even while the agent is unreachable.
	r.updateLicenseAnnotations(ctx, cluster, logger)

	// Always renew token if needed. The ServiceAccount lives in this (the management) cluster,
	// so no remote reachability is required, unlike the push-mode equivalent.
	if r.shouldRenewTokenRequest(sveltosClusterScope, logger) {
		if err := r.handlePullModeTokenRequestRenewal(ctx, sveltosClusterScope, logger); err != nil {
			errorMessage := err.Error()
			cluster.Status.FailureMessage = &errorMessage
		}
	}

	// Once sveltos-applier confirms it applied the renewed kubeconfig, remove the
	// ConfigurationGroup/ConfigurationBundle that carried it so the plaintext token does not
	// linger as a readable object longer than necessary.
	r.terminatePullModeTokenRenewalTrackingIfProvisioned(ctx, cluster, logger)

	if !cluster.Status.Ready {
		return
	}

	if cluster.Status.AgentLastReportTime == nil {
		return
	}

	lastReportAge := time.Since(cluster.Status.AgentLastReportTime.Time)

	maxAllowedAge := 10 * time.Minute

	if lastReportAge > maxAllowedAge {
		keepAliveError := &pullmode.AgentHeartbeatTimeoutError{}
		msg := keepAliveError.Error()
		sveltosClusterScope.SveltosCluster.Status.FailureMessage = &msg
	}

	updateAgentLastHeartbeatMetric(string(libsveltosv1beta1.ClusterTypeSveltos),
		cluster.Namespace, cluster.Name, cluster.Status.AgentLastReportTime.Time, logger)

	r.updateConnectionStatus(sveltosClusterScope, logger)
	updateClusterConnectionStatusMetric(string(libsveltosv1beta1.ClusterTypeSveltos),
		sveltosClusterScope.SveltosCluster.Namespace, sveltosClusterScope.SveltosCluster.Name,
		sveltosClusterScope.SveltosCluster.Status.ConnectionStatus, logger)
	updateConnectionFailuresMetric(string(libsveltosv1beta1.ClusterTypeSveltos),
		sveltosClusterScope.SveltosCluster.Namespace, sveltosClusterScope.SveltosCluster.Name,
		sveltosClusterScope.SveltosCluster.Status.ConnectionFailures, logger)
}

// getPullModeManagementClusterEndpoint reads the ConfigMap sveltosctl creates, at registration
// time, at the same name/namespace as the SveltosCluster's own ServiceAccount, holding the
// management cluster's externally reachable API server address (--management-cluster-url) and
// the CA data that validates it. r.Config's Host and CAData are not used here: they are this
// reconciler's own in-cluster view, which is typically an internal address the managed cluster
// cannot reach, and is not guaranteed to share a CA with the external endpoint either.
// The ConfigMap may also carry an optional tls-server-name, returned as tlsServerName ("" when
// absent), to verify the endpoint's certificate against when it does not carry the endpoint's
// hostname as a SAN.
func (r *SveltosClusterReconciler) getPullModeManagementClusterEndpoint(ctx context.Context,
	namespace, name string) (server string, caData []byte, tlsServerName string, err error) {

	configMap := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, configMap); err != nil {
		return "", nil, "", err
	}

	server, ok := configMap.Data[pullModeManagementClusterURLConfigMapKey]
	if !ok || server == "" {
		return "", nil, "", fmt.Errorf("configmap %s/%s does not contain a %q key", namespace, name,
			pullModeManagementClusterURLConfigMapKey)
	}

	ca, ok := configMap.Data[pullModeManagementClusterCAConfigMapKey]
	if !ok || ca == "" {
		return "", nil, "", fmt.Errorf("configmap %s/%s does not contain a %q key", namespace, name,
			pullModeManagementClusterCAConfigMapKey)
	}

	// Optional: absent (or empty) means no tls-server-name in the renewed kubeconfig
	tlsServerName = configMap.Data[pullModeManagementClusterTLSServerNameConfigMapKey]

	return server, []byte(ca), tlsServerName, nil
}

// handlePullModeTokenRequestRenewal renews the token for a pull-mode SveltosCluster's
// ServiceAccount. Unlike the push-mode equivalent (handleTokenRequestRenewal), the
// ServiceAccount lives in this (the management) cluster rather than the managed cluster, so
// the TokenRequest is issued against r.Config (this reconciler's own, local rest.Config)
// instead of a remote one. The renewed kubeconfig cannot be written directly to a Secret in
// the managed cluster (pull mode clusters are not reachable from the management cluster); it
// is instead delivered through the pull-mode ConfigurationGroup/ConfigurationBundle transport,
// the same mechanism used to deliver every other pull-mode resource, for sveltos-applier to
// pick up and apply locally.
func (r *SveltosClusterReconciler) handlePullModeTokenRequestRenewal(ctx context.Context,
	sveltosClusterScope *scope.SveltosClusterScope, logger logr.Logger) error {

	sveltosCluster := sveltosClusterScope.SveltosCluster
	opt := sveltosCluster.Spec.TokenRequestRenewalOption
	if opt == nil || opt.SAName == "" || opt.SANamespace == "" {
		// Nothing to renew. sveltosctl always sets SAName/SANamespace for pull-mode clusters
		// registered with --token, so this only happens if TokenRequestRenewalOption was set
		// (or misconfigured) some other way.
		return nil
	}

	saExpirationInSecond := r.getEffectiveTokenDurationInSecond(opt)

	// r.Config is this reconciler's own, local rest.Config: correct for actually reaching this
	// (the management) cluster's apiserver to issue the TokenRequest below, but its Host is
	// typically a cluster-internal address (e.g. the kubernetes.default.svc ClusterIP) that the
	// managed cluster cannot reach, and its CAData is not guaranteed to validate the externally
	// reachable endpoint either (observed on Civo: the external load balancer presents a
	// certificate from a different CA than the in-cluster one). The kubeconfig embedded for
	// sveltos-applier must instead use the address and CA captured at registration time
	// (sveltosctl's --management-cluster-url, validated by its own ambient config.CAData), so
	// read those back here rather than reusing r.Config.Host/CAData.
	managementClusterURL, managementClusterCA, managementClusterTLSServerName, err :=
		r.getPullModeManagementClusterEndpoint(ctx, opt.SANamespace, opt.SAName)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster endpoint for pull mode cluster")
		return err
	}

	tokenRequest, err := r.getServiceAccountTokenRequest(ctx, &r.Config, opt.SANamespace, opt.SAName,
		saExpirationInSecond, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get tokenRequest for pull mode cluster")
		return err
	}

	opt.RenewTokenRequestInterval = r.adjustTokenRequestRenewalOption(opt, tokenRequest, logger)

	kubeconfigServerConfig := r.Config
	kubeconfigServerConfig.Host = managementClusterURL
	kubeconfigServerConfig.CAData = managementClusterCA
	kubeconfigData := r.getKubeconfigFromToken(opt.SANamespace, opt.SAName, tokenRequest.Token,
		managementClusterTLSServerName, &kubeconfigServerConfig)

	uSecret, err := runtime.DefaultUnstructuredConverter.ToUnstructured(
		getPullModeKubeconfigSecret(r.SveltosNamespace, sveltosCluster.Name, kubeconfigData))
	if err != nil {
		return err
	}

	resources := map[string][]unstructured.Unstructured{
		pullModeKubeconfigResourceKey: {{Object: uSecret}},
	}

	err = pullmode.StageResourcesForDeployment(ctx, r.Client, sveltosCluster.Namespace, sveltosCluster.Name,
		libsveltosv1beta1.SveltosClusterKind, sveltosCluster.Name, libsveltosv1beta1.FeatureTokenRenewal,
		resources, true, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to stage renewed kubeconfig for pull mode cluster")
		return err
	}

	// sveltos-applier's deployResourcesInConfigurationBundle dereferences SourceRef whenever the
	// ConfigurationBundle doesn't set ReferencedObjectKind (which ours never does, since it isn't
	// about a ClusterProfile/Profile-managed resource), so this must be set, matching what every
	// other requestor (classifier, addon-controller) already does.
	sourceRef := corev1.ObjectReference{
		APIVersion: libsveltosv1beta1.GroupVersion.String(),
		Kind:       libsveltosv1beta1.SveltosClusterKind,
		Namespace:  sveltosCluster.Namespace,
		Name:       sveltosCluster.Name,
		UID:        sveltosCluster.UID,
	}

	err = pullmode.CommitStagedResourcesForDeployment(ctx, r.Client, sveltosCluster.Namespace, sveltosCluster.Name,
		libsveltosv1beta1.SveltosClusterKind, sveltosCluster.Name, libsveltosv1beta1.FeatureTokenRenewal, logger,
		pullmode.WithSourceRef(&sourceRef))
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to commit renewed kubeconfig for pull mode cluster")
		return err
	}

	sveltosCluster.Status.LastReconciledTokenRequestAt = time.Now().Format(time.RFC3339)
	return nil
}

// getPullModeKubeconfigSecret builds the Secret sveltos-applier expects to find with its
// kubeconfig to reach the management cluster, matching exactly what sveltosctl's
// "register cluster --pullmode --token" applies to the managed cluster at registration time.
// sveltosNamespace is this reconciler's own namespace (r.SveltosNamespace): by convention every
// Sveltos component is deployed into the same namespace name on both the management and the
// managed cluster, so this is also where sveltos-applier's kubeconfig Secret lives there.
func getPullModeKubeconfigSecret(sveltosNamespace, clusterName, kubeconfigData string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sveltosNamespace,
			Name:      clusterName + pullModeKubeconfigSecretNamePostfix,
		},
		Data: map[string][]byte{
			pullModeKubeconfigSecretKey: []byte(kubeconfigData),
		},
	}
}

// terminatePullModeTokenRenewalTrackingIfProvisioned deletes the ConfigurationGroup/
// ConfigurationBundle that carried a renewed kubeconfig once sveltos-applier confirms it
// applied it. This is a no-op (cheap Get, not found) on every reconcile where there is
// nothing pending, which is the common case between renewals.
func (r *SveltosClusterReconciler) terminatePullModeTokenRenewalTrackingIfProvisioned(ctx context.Context,
	sveltosCluster *libsveltosv1beta1.SveltosCluster, logger logr.Logger) {

	status, err := pullmode.GetDeploymentStatus(ctx, r.Client, sveltosCluster.Namespace, sveltosCluster.Name,
		libsveltosv1beta1.SveltosClusterKind, sveltosCluster.Name, libsveltosv1beta1.FeatureTokenRenewal, logger)
	if err != nil || status == nil || status.DeploymentStatus == nil {
		return
	}

	if *status.DeploymentStatus != libsveltosv1beta1.FeatureStatusProvisioned {
		return
	}

	err = pullmode.TerminateDeploymentTracking(ctx, r.Client, sveltosCluster.Namespace, sveltosCluster.Name,
		libsveltosv1beta1.SveltosClusterKind, sveltosCluster.Name, libsveltosv1beta1.FeatureTokenRenewal, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to terminate token-renewal deployment tracking")
	}
}

// updateLicenseAnnotations relays the sveltos-license Secret's payload/signature bytes
// (base64-encoded) onto the SveltosCluster, since sveltos-applier cannot reach that Secret
// directly (it lives in a different namespace than sveltos-applier's constrained RBAC
// covers). sveltos-applier independently re-verifies the signature itself; this only
// transports the bytes, it does not assert validity.
//
// The annotations are set whenever the signature verifies, even if the license itself is
// expired, so sveltos-applier can distinguish "a license is present but expired" from
// "no license at all". They are cleared when no signed payload could be extracted (missing
// Secret, missing keys, or a signature that doesn't verify).
//
// This runs every minute (the pull-mode reconcile cadence), but the license itself changes
// rarely. cluster.Annotations is only mutated when the value actually differs from what's
// already there, so an unchanged license produces no diff for the scope's patch helper to
// persist, and no SveltosCluster watch event fires — other components (e.g. addon-controller)
// watch SveltosCluster to trigger their own reconciliation, and shouldn't be woken up every
// minute for a no-op.
func (r *SveltosClusterReconciler) updateLicenseAnnotations(ctx context.Context,
	cluster *libsveltosv1beta1.SveltosCluster, logger logr.Logger) {

	publicKey, err := license.GetPublicKey()
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get license public key: %v", err))
		return
	}

	result := license.VerifyLicenseSecret(ctx, r.Client, r.SveltosNamespace, publicKey, logger)

	if result.PayloadData == nil {
		if cluster.Annotations == nil {
			return
		}
		_, hasPayload := cluster.Annotations[license.LicensePayloadAnnotation]
		_, hasSignature := cluster.Annotations[license.LicenseSignatureAnnotation]
		if !hasPayload && !hasSignature {
			return
		}
		delete(cluster.Annotations, license.LicensePayloadAnnotation)
		delete(cluster.Annotations, license.LicenseSignatureAnnotation)
		return
	}

	payloadAnnotation := base64.StdEncoding.EncodeToString(result.PayloadData)
	signatureAnnotation := base64.StdEncoding.EncodeToString(result.SignatureData)

	if cluster.Annotations != nil &&
		cluster.Annotations[license.LicensePayloadAnnotation] == payloadAnnotation &&
		cluster.Annotations[license.LicenseSignatureAnnotation] == signatureAnnotation {

		return
	}

	if cluster.Annotations == nil {
		cluster.Annotations = map[string]string{}
	}
	cluster.Annotations[license.LicensePayloadAnnotation] = payloadAnnotation
	cluster.Annotations[license.LicenseSignatureAnnotation] = signatureAnnotation
}

// serviceAccountInfo holds the parsed ServiceAccount details
type serviceAccountInfo struct {
	Namespace string
	Name      string
}

// ParseServiceAccountUsername parses a Kubernetes username and extracts
// the ServiceAccount namespace and name if it's a ServiceAccount.
// ServiceAccount usernames follow the format: system:serviceaccount:NAMESPACE:NAME
func ParseServiceAccountUsername(username string) (*serviceAccountInfo, bool) {
	const prefix = "system:serviceaccount:"

	if !strings.HasPrefix(username, prefix) {
		return nil, false
	}

	// Remove the prefix
	remainder := strings.TrimPrefix(username, prefix)

	const two = 2
	// Split by ":" to get namespace and name
	parts := strings.SplitN(remainder, ":", two)
	if len(parts) != two {
		return nil, false
	}

	return &serviceAccountInfo{
		Namespace: parts[0],
		Name:      parts[1],
	}, true
}

func whoami(ctx context.Context, config *rest.Config, logger logr.Logger) (*serviceAccountInfo, error) {
	// Create clientset
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("error creating clientset: %w", err)
	}

	// Create SelfSubjectReview
	review := &authenticationv1.SelfSubjectReview{}

	result, err := clientset.AuthenticationV1().SelfSubjectReviews().Create(
		ctx, review, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("error creating SelfSubjectReview: %w", err)
	}

	username := result.Status.UserInfo.Username
	if saInfo, ok := ParseServiceAccountUsername(username); ok {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("ServiceAccount %s", *saInfo))
		return saInfo, nil
	}

	return nil, nil
}

func (r *SveltosClusterReconciler) getServiceAccountDetails(ctx context.Context,
	sveltosCluster *libsveltosv1beta1.SveltosCluster, config *rest.Config, logger logr.Logger,
) (saNamespace, saName string, err error) {

	if sveltosCluster.Spec.TokenRequestRenewalOption != nil &&
		sveltosCluster.Spec.TokenRequestRenewalOption.SANamespace != "" &&
		sveltosCluster.Spec.TokenRequestRenewalOption.SAName != "" {

		saNamespace = sveltosCluster.Spec.TokenRequestRenewalOption.SANamespace
		saName = sveltosCluster.Spec.TokenRequestRenewalOption.SAName
	} else {
		saInfo, err := whoami(ctx, config, logger)
		if err != nil {
			logger.Error(err, "failed to run whoami")
			return "", "", err
		}
		if saInfo != nil {
			saNamespace = saInfo.Namespace
			saName = saInfo.Name
		}
	}

	if saNamespace != "" && saName != "" {
		logger.V(logs.LogDebug).Info(fmt.Sprintf(
			"Using ServiceAccount %s/%s to renew token",
			saNamespace, saName))
	}

	return saNamespace, saName, nil
}

func calculateActiveWindowHash(activeWindow *libsveltosv1beta1.ActiveWindow) []byte {
	if activeWindow == nil {
		return nil
	}

	h := sha256.New()
	var config string
	config += activeWindow.From
	config += activeWindow.To

	h.Write([]byte(config))
	return h.Sum(nil)
}
