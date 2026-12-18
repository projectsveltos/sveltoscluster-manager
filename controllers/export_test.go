/*
Copyright 2024. projectsveltos.io. All rights reserved.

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

import "github.com/prometheus/client_golang/prometheus"

func SeedClusterMetrics(kind, namespace, name string) {
	clusterConnectivityGauge.WithLabelValues(kind, namespace, name).Set(StatusDisconnected)
	connectionFailuresGauge.WithLabelValues(kind, namespace, name).Set(3)
	kubernetesVersionGauge.WithLabelValues(kind, namespace, name, "v1.36.0").Set(1)
	agentLastHeartbeatTimestampGauge.WithLabelValues(kind, namespace, name).SetToCurrentTime()
}

// TakeClusterMetrics reports which series were present and removes them for test isolation.
func TakeClusterMetrics(kind, namespace, name string) []string {
	labels := prometheus.Labels{labelClusterType: kind, labelClusterNamespace: namespace, labelClusterName: name}
	var found []string
	for metric, gauge := range map[string]*prometheus.GaugeVec{
		"connectivity": clusterConnectivityGauge,
		"failures":     connectionFailuresGauge,
		"version":      kubernetesVersionGauge,
		"heartbeat":    agentLastHeartbeatTimestampGauge,
	} {
		if gauge.DeletePartialMatch(labels) > 0 {
			found = append(found, metric)
		}
	}
	return found
}

var (
	ShouldRenewTokenRequest                            = (*SveltosClusterReconciler).shouldRenewTokenRequest
	GetTokenExpiration                                 = (*SveltosClusterReconciler).getTokenExpiration
	AdjustTokenRequestRenewalOption                    = (*SveltosClusterReconciler).adjustTokenRequestRenewalOption
	GetServiceAccountTokenRequest                      = (*SveltosClusterReconciler).getServiceAccountTokenRequest
	ReconcilePullModeCluster                           = (*SveltosClusterReconciler).reconcilePullModeCluster
	UpdateLicenseAnnotations                           = (*SveltosClusterReconciler).updateLicenseAnnotations
	HandlePullModeTokenRequestRenewal                  = (*SveltosClusterReconciler).handlePullModeTokenRequestRenewal
	GetPullModeManagementClusterEndpoint               = (*SveltosClusterReconciler).getPullModeManagementClusterEndpoint
	TerminatePullModeTokenRenewalTrackingIfProvisioned = (*SveltosClusterReconciler).terminatePullModeTokenRenewalTrackingIfProvisioned
)

var (
	GetPullModeKubeconfigSecret = getPullModeKubeconfigSecret
)

const (
	PullModeKubeconfigSecretNamePostfix      = pullModeKubeconfigSecretNamePostfix
	PullModeKubeconfigSecretKey              = pullModeKubeconfigSecretKey
	PullModeManagementClusterURLConfigMapKey = pullModeManagementClusterURLConfigMapKey
	PullModeManagementClusterCAConfigMapKey  = pullModeManagementClusterCAConfigMapKey
	DeleteRequeueAfter                       = deleteRequeueAfter
	DefaultConnectionCheckInterval           = defaultConnectionCheckInterval
	MinConnectionCheckInterval               = minConnectionCheckInterval

	PullModeManagementClusterTLSServerNameConfigMapKey = pullModeManagementClusterTLSServerNameConfigMapKey
)

var (
	HandleAutomaticPauseUnPause = handleAutomaticPauseUnPause
	GetConnectionCheckInterval  = getConnectionCheckInterval
)

var (
	GetResourcesMatchinResourceSelector = getResourcesMatchinResourceSelector
	IsMatchForLua                       = isMatchForLua
	ValidateCheck                       = validateCheck
)
