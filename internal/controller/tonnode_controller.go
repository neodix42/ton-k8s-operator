/*
Copyright 2026.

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

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
)

const stickyPlacementSpecHashAnnotationKey = "ton.ton.org/sticky-placement-spec-hash"

const (
	defaultImageTag                    = "ghcr.io/neodix42/mytonctrl:v1.0.0"
	defaultImage                       = defaultImageTag + "@sha256:c8095e8d2e0256271430d4927c83e1587e71befcb7247bb8bf3e1ca7aa9e5402"
	chartImageTag                      = "ghcr.io/neodix42/mytonctrl:v1.0.5"
	chartImage                         = chartImageTag + "@sha256:ab45285c12ff1b7cc8cac8ccad9225727cf034e18cbdc52ef2e3cb2dbd8997c9"
	defaultTonImageTag                 = "ghcr.io/ton-blockchain/ton:v2026.08-amd64"
	defaultTonImage                    = defaultTonImageTag + "@sha256:acaada666bdddcfa9689a000d9d96f5a05ff6bbf0e6324f9f08cfccda50a1929"
	chartTonImageTag                   = "ghcr.io/ton-blockchain/ton:v2026.10-amd64"
	chartTonImage                      = chartTonImageTag + "@sha256:8fc28338ed4fd720732bc865251a7bf2fd73a8de8ce53b19ecf07eab23736134"
	defaultReplicas              int32 = 1
	defaultTonWorkSize                 = "700Gi"
	defaultTonSourceSize               = "20Gi"
	defaultMyTonCoreSize               = "20Gi"
	defaultMyTonCtrlSize               = "20Gi"
	defaultCPURequest                  = "16000m"
	defaultMemoryRequest               = "64Gi"
	defaultCPULimit                    = "128000m"
	defaultMemoryLimit                 = "256Gi"
	defaultNetwork                     = "mainnet"
	defaultValidatorPort         int32 = 30001
	defaultLiteServerPort        int32 = 30003
	defaultQuicPort              int32 = 31001
	defaultConsolePort           int32 = 30002
	defaultKeyProvider                 = "vault"
	defaultKeysTmpfsSize               = "128Mi"
	defaultWalletsTmpfsSize            = "512Mi"
	defaultKeyBundlePVCSize            = "5Gi"
	defaultKeyBundleFileName           = "keys.bundle.enc"
	defaultKeyBundleMetaFileName       = "keys.bundle.meta"

	tonContainerName = "ton-node"
	tonWorkClaimName = "ton-work"
	tonSourceClaim   = "ton-src"
	myTonCoreClaim   = "mytoncore"
	myTonCtrlClaim   = "mytonctrl"
	keyBundleClaim   = "keybundle"

	headlessServiceSuffix    = "headless"
	bootstrapConfigVolume    = "bootstrap-config"
	bootstrapConfigMountPath = "/bootstrap"
	configSecretKey          = "config.json"
	keysTmpfsVolume          = "ton-keys-tmpfs"
	walletsTmpfsVolume       = "wallets-tmpfs"
	keyBundleMountPath       = "/var/ton-key-bundle"
	persistentLayoutInitName = "prepare-persistent-layout"
	keyRestoreContainerName  = "key-restore"

	readyConditionType = "Ready"

	holdOnFailureEntrypointScript = `ulimit -c 0; /opt/mytonctrl/venv/bin/python /usr/local/lib/mytonctrl/entrypoint.py "$@"; rc=$?; if [ "$rc" -ne 0 ]; then echo "ton-node entrypoint exited with rc=${rc}; sleeping for debug because spec.debug.holdOnFailure=true"; sleep infinity; fi; exit "$rc"`

	// kubetonPauseReplicasAnnotationKey stores the pre-pause replica count on TonNode/StatefulSet.
	// When present with a parseable integer value, reconciliation keeps StatefulSet replicas at 0.
	kubetonPauseReplicasAnnotationKey = "ton.ton.org/kubeton-paused-replicas"
	// stickyOrdinalNodeMapAnnotationKey persists the stable StatefulSet ordinal->node assignment.
	stickyOrdinalNodeMapAnnotationKey = "ton.ton.org/sticky-ordinal-node-map"

	stickyRemapPodGoneTimeout   = 10 * time.Minute
	stickyRemapPodAssignTimeout = 15 * time.Minute
	stickyRemapPollInterval     = 2 * time.Second

	customParametersEnvName   = "CUSTOM_PARAMETERS"
	exporterContainerPortName = "exporter-tcp"

	storageClassDefaultAnnotationValue = "true"
)

var (
	exporterAddressEqualsPattern = regexp.MustCompile(`(^|\s)--exporter-address=([^\s]+)`)
	exporterAddressSpacedPattern = regexp.MustCompile(`(^|\s)--exporter-address\s+([^\s]+)`)
)

// TonNodeReconciler reconciles a TonNode object
type TonNodeReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	DMZGatewayImage string
	apiReader       client.Reader
}

// +kubebuilder:rbac:groups=ton.ton.org,resources=tonnodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ton.ton.org,resources=tonnodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ton.ton.org,resources=tonnodes/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *TonNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var tonNode tonv1alpha1.TonNode
	if err := r.Get(ctx, req.NamespacedName, &tonNode); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	replicas := desiredReplicas(&tonNode)
	targetStatefulSetReplicas := desiredStatefulSetReplicas(&tonNode)
	pausedReplicas, pauseRequested := pausedReplicasAnnotation(&tonNode)
	if tonNode.Spec.ConfigRef != nil && replicas > 1 {
		message := "spec.configRef supports replicas=1 only to avoid sharing a single config.json across replicas"
		if err := r.updateStatus(ctx, &tonNode, 0, "", false, "InvalidSpec", message); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("TonNode spec is not reconcilable", "name", req.NamespacedName, "reason", message)
		return ctrl.Result{}, nil
	}
	if message := validateKeyManagementSpec(&tonNode); message != "" {
		if err := r.updateStatus(ctx, &tonNode, 0, "", false, "InvalidSpec", message); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("TonNode spec is not reconcilable", "name", req.NamespacedName, "reason", message)
		return ctrl.Result{}, nil
	}
	if message := validateRuntimeSpec(&tonNode); message != "" {
		if err := r.updateStatus(ctx, &tonNode, 0, "", false, "InvalidSpec", message); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("TonNode spec is not reconcilable", "name", req.NamespacedName, "reason", message)
		return ctrl.Result{}, nil
	}

	storageClassName, err := r.detectStorageClassName(ctx, &tonNode)
	if err != nil {
		return ctrl.Result{}, err
	}
	if storageClassName == nil {
		message := "no StorageClass found. Install/provide a StorageClass or set spec.storage.storageClassName"
		if err := r.updateStatus(ctx, &tonNode, 0, "", false, "StorageClassMissing", message); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("TonNode blocked waiting for StorageClass", "name", req.NamespacedName)
		return ctrl.Result{}, nil
	}

	serviceName := fmt.Sprintf("%s-%s", tonNode.Name, headlessServiceSuffix)
	if err := r.reconcileValidatorServiceAccount(ctx, &tonNode); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileHeadlessService(ctx, &tonNode, serviceName); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileDMZServices(ctx, &tonNode); err != nil {
		return ctrl.Result{}, err
	}

	sts, err := r.reconcileStatefulSet(ctx, &tonNode, serviceName, storageClassName)
	if err != nil {
		return ctrl.Result{}, err
	}
	remapped, err := r.enforceStickyOrdinalPlacement(ctx, &tonNode, sts)
	if err != nil {
		return ctrl.Result{}, err
	}
	if remapped {
		if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
			return ctrl.Result{}, err
		}
	}

	isReady := false
	reason := "Reconciling"
	message := fmt.Sprintf("ready replicas %d/%d", sts.Status.ReadyReplicas, targetStatefulSetReplicas)
	if pauseRequested {
		reason = "Paused"
		if sts.Status.ReadyReplicas == 0 {
			isReady = true
			message = fmt.Sprintf("pause requested (%s=%d); all TON replicas are stopped", kubetonPauseReplicasAnnotationKey, pausedReplicas)
		} else {
			message = fmt.Sprintf("pause requested (%s=%d); draining replicas, ready=%d", kubetonPauseReplicasAnnotationKey, pausedReplicas, sts.Status.ReadyReplicas)
		}
	} else {
		isReady = sts.Status.ReadyReplicas >= targetStatefulSetReplicas
		if isReady {
			reason = "Ready"
			message = "all TON replicas are ready"
		}
	}

	if err := r.updateStatus(ctx, &tonNode, sts.Status.ReadyReplicas, serviceName, isReady, reason, message); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TonNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.apiReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&tonv1alpha1.TonNode{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Watches(&corev1.ServiceAccount{}, handler.EnqueueRequestsFromMapFunc(r.tonNodesUsingDefaultPullSecrets),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(object client.Object) bool {
				return object.GetName() == defaultServiceAccountName
			}))).
		Named("tonnode").
		Complete(r)
}

func (r *TonNodeReconciler) reconcileHeadlessService(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	serviceName string,
) error {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: tonNode.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		labels := labelsForTonNode(tonNode)
		service.Labels = labels
		service.Spec.Selector = labels
		service.Spec.ClusterIP = corev1.ClusterIPNone
		service.Spec.PublishNotReadyAddresses = true
		service.Spec.Ports = []corev1.ServicePort{
			{
				Name:       "validator-udp",
				Port:       desiredValidatorPort(tonNode),
				Protocol:   corev1.ProtocolUDP,
				TargetPort: intstr.FromInt32(desiredValidatorPort(tonNode)),
			},
			{
				Name:       "quic-udp",
				Port:       desiredQuicPort(tonNode),
				Protocol:   corev1.ProtocolUDP,
				TargetPort: intstr.FromInt32(desiredQuicPort(tonNode)),
			},
			{
				Name:       "liteserver-tcp",
				Port:       desiredLiteServerPort(tonNode),
				Protocol:   corev1.ProtocolTCP,
				TargetPort: intstr.FromInt32(desiredLiteServerPort(tonNode)),
			},
			{
				Name:       "console-tcp",
				Port:       desiredConsolePort(tonNode),
				Protocol:   corev1.ProtocolTCP,
				TargetPort: intstr.FromInt32(desiredConsolePort(tonNode)),
			},
		}
		return controllerutil.SetControllerReference(tonNode, service, r.Scheme)
	})
	return err
}

func (r *TonNodeReconciler) reconcileStatefulSet(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	serviceName string,
	storageClassName *string,
) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tonNode.Name,
			Namespace: tonNode.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		placementSpec := tonNode.Spec.DeepCopy()
		placementSpec.Replicas = nil
		placementJSON, err := json.Marshal(placementSpec)
		if err != nil {
			return err
		}
		if dmzRoutingEnabled(tonNode) {
			placementJSON = append(placementJSON, tonNode.Annotations[dmzPublicIPAnnotation]...)
		}
		specHash := fmt.Sprintf("%x", sha256.Sum256(placementJSON))
		previousSpecHash := annotationValue(sts.Annotations, stickyPlacementSpecHashAnnotationKey)
		previousHostnames := stickyNodeHostnamesFromAffinity(sts.Spec.Template.Spec.Affinity)
		previousStrategy := sts.Spec.UpdateStrategy.Type
		labels := labelsForTonNode(tonNode)
		replicas := desiredStatefulSetReplicas(tonNode)
		mapReplicas := int(desiredReplicas(tonNode))
		publicIP, err := r.desiredPublicIPEnv(ctx, tonNode)
		if err != nil {
			return err
		}

		currentOrdinalNodeMap, err := r.currentOrdinalNodeMap(ctx, tonNode.Namespace, tonNode.Name, labels)
		if err != nil {
			return err
		}
		existingOrdinalNodeMap, _ := parseOrdinalNodeMapAnnotation(annotationValue(sts.Annotations, stickyOrdinalNodeMapAnnotationKey))
		effectiveOrdinalNodeMap := mergeOrdinalNodeMaps(existingOrdinalNodeMap, currentOrdinalNodeMap, mapReplicas)

		stickyNodeHostnames, err := r.desiredStickyNodeHostnames(
			ctx,
			tonNode,
			sts.Spec.Template.Spec.Affinity,
			labels,
			effectiveOrdinalNodeMap,
			mapReplicas,
		)
		if err != nil {
			return err
		}
		effectiveOrdinalNodeMap = completeOrdinalNodeMapFromStickyHostnames(
			effectiveOrdinalNodeMap,
			stickyNodeHostnames,
			mapReplicas,
		)

		sts.Labels = labels
		sts.Annotations = setAnnotationValue(
			sts.Annotations,
			stickyOrdinalNodeMapAnnotationKey,
			formatOrdinalNodeMapAnnotation(effectiveOrdinalNodeMap, mapReplicas),
		)
		sts.Annotations = setAnnotationValue(sts.Annotations, stickyPlacementSpecHashAnnotationKey, specHash)
		sts.Spec.Replicas = ptr.To(replicas)
		sts.Spec.ServiceName = serviceName
		sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		if sts.Spec.PodManagementPolicy == "" {
			sts.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
		}
		desiredTemplate := r.desiredPodTemplate(tonNode, labels, publicIP, stickyNodeHostnames)
		placementOnly := previousSpecHash == specHash
		if previousSpecHash == "" {
			// An older operator did not record the spec hash. Ignore only the
			// generated node affinity and API-defaulted zero fields when checking
			// that its first placement expansion can keep existing pods running.
			previousTemplate := sts.Spec.Template.DeepCopy()
			if previousTemplate.Spec.Affinity == nil {
				previousTemplate.Spec.Affinity = &corev1.Affinity{}
			}
			previousTemplate.Spec.Affinity.NodeAffinity = desiredTemplate.Spec.Affinity.NodeAffinity
			placementOnly = apiequality.Semantic.DeepDerivative(&desiredTemplate, previousTemplate)
		}
		// An operator upgrade can change pod identity without changing the CR.
		// Roll out the new identity even when a previous scale-up set OnDelete.
		previousPodSpec := &sts.Spec.Template.Spec
		if previousPodSpec.ServiceAccountName != desiredTemplate.Spec.ServiceAccountName ||
			!ptr.Equal(previousPodSpec.AutomountServiceAccountToken, desiredTemplate.Spec.AutomountServiceAccountToken) {
			placementOnly = false
		}
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
		// Growing a placement allowlist must not restart existing validators.
		// Persist OnDelete across reconciles until a non-replica spec edit
		// requests an intentional rollout. Comparing the CR hash also avoids
		// treating API-defaulted Pod fields as intentional template changes.
		if placementOnly && (previousStrategy == appsv1.OnDeleteStatefulSetStrategyType ||
			(sts.Spec.Template.Spec.Affinity != nil && !reflect.DeepEqual(previousHostnames, stickyNodeHostnames))) {
			sts.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
		}
		sts.Spec.Template = desiredTemplate
		sts.Spec.VolumeClaimTemplates = desiredVolumeClaims(tonNode, storageClassName)
		return controllerutil.SetControllerReference(tonNode, sts, r.Scheme)
	})
	if err != nil {
		return nil, err
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
		return nil, err
	}
	return sts, nil
}

func (r *TonNodeReconciler) enforceStickyOrdinalPlacement(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	sts *appsv1.StatefulSet,
) (bool, error) {
	if tonNode == nil || sts == nil {
		return false, nil
	}
	if !stickyPlacementEnabled(tonNode) {
		return false, nil
	}

	targetReplicas := int(desiredStatefulSetReplicas(tonNode))
	if targetReplicas < 1 {
		return false, nil
	}

	expectedMap, valid := parseOrdinalNodeMapAnnotation(annotationValue(sts.Annotations, stickyOrdinalNodeMapAnnotationKey))
	if !valid || !ordinalNodeMapComplete(expectedMap, targetReplicas) {
		return false, nil
	}
	expectedNodes, complete := orderedOrdinalNodes(expectedMap, targetReplicas)
	if !complete {
		return false, nil
	}
	if len(uniqueSortedStrings(expectedNodes)) != len(expectedNodes) {
		return false, nil
	}

	eligibleHostnames, err := r.eligibleStickyNodeHostnames(ctx, tonNode)
	if err != nil {
		return false, err
	}
	if !allExpectedNodesEligible(expectedNodes, eligibleHostnames) {
		return false, nil
	}

	labels := labelsForTonNode(tonNode)
	currentMap, err := r.currentOrdinalNodeMap(ctx, tonNode.Namespace, tonNode.Name, labels)
	if err != nil {
		return false, err
	}
	if !ordinalNodeMapComplete(currentMap, targetReplicas) {
		return false, nil
	}
	if ordinalNodeMapMatches(expectedMap, currentMap, targetReplicas) {
		return false, nil
	}

	log := logf.FromContext(ctx)
	log.Info("Detected StatefulSet ordinal->node drift; restoring sticky placement", "namespace", tonNode.Namespace, "statefulSet", sts.Name)
	if err := r.restoreOrdinalNodePlacement(ctx, tonNode, sts.Name, labels, expectedNodes); err != nil {
		return false, err
	}
	return true, nil
}

func (r *TonNodeReconciler) restoreOrdinalNodePlacement(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	stsName string,
	labels map[string]string,
	expectedNodes []string,
) error {
	if len(expectedNodes) == 0 {
		return nil
	}

	publicIP, err := r.desiredPublicIPEnv(ctx, tonNode)
	if err != nil {
		return err
	}

	fullStickyHostnames := uniqueSortedStrings(expectedNodes)
	if err := r.updateStatefulSetStickyStep(
		ctx,
		tonNode,
		stsName,
		labels,
		publicIP,
		fullStickyHostnames,
		0,
		appsv1.OnDeleteStatefulSetStrategyType,
	); err != nil {
		return err
	}
	if err := r.waitStatefulSetPodsGone(ctx, tonNode.Namespace, stsName, labels, stickyRemapPodGoneTimeout); err != nil {
		return err
	}

	seenNodes := make(map[string]struct{}, len(expectedNodes))
	allowedNodes := make([]string, 0, len(expectedNodes))
	for ordinal := range expectedNodes {
		expectedNode := expectedNodes[ordinal]
		if _, seen := seenNodes[expectedNode]; !seen {
			allowedNodes = append(allowedNodes, expectedNode)
			seenNodes[expectedNode] = struct{}{}
			allowedNodes = uniqueSortedStrings(allowedNodes)
		}

		if err := r.updateStatefulSetStickyStep(
			ctx,
			tonNode,
			stsName,
			labels,
			publicIP,
			allowedNodes,
			int32(ordinal+1),
			appsv1.OnDeleteStatefulSetStrategyType,
		); err != nil {
			return err
		}

		podName := fmt.Sprintf("%s-%d", stsName, ordinal)
		if err := r.waitPodScheduledOnExpectedNode(
			ctx,
			tonNode.Namespace,
			podName,
			expectedNode,
			stickyRemapPodAssignTimeout,
		); err != nil {
			return err
		}
	}

	return r.updateStatefulSetStickyStep(
		ctx,
		tonNode,
		stsName,
		labels,
		publicIP,
		fullStickyHostnames,
		int32(len(expectedNodes)),
		appsv1.RollingUpdateStatefulSetStrategyType,
	)
}

func (r *TonNodeReconciler) updateStatefulSetStickyStep(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	stsName string,
	labels map[string]string,
	publicIP corev1.EnvVar,
	stickyHostnames []string,
	replicas int32,
	strategy appsv1.StatefulSetUpdateStrategyType,
) error {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Name: stsName, Namespace: tonNode.Namespace}, sts); err != nil {
		return err
	}

	if sts.Spec.PodManagementPolicy == "" {
		sts.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
	}
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: strategy}
	sts.Spec.Replicas = ptr.To(replicas)
	sts.Spec.Template = r.desiredPodTemplate(tonNode, labels, publicIP, stickyHostnames)
	return r.Update(ctx, sts)
}

func (r *TonNodeReconciler) waitStatefulSetPodsGone(
	ctx context.Context,
	namespace string,
	stsName string,
	labels map[string]string,
	timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)
	for {
		pods, err := r.listStatefulSetPods(ctx, namespace, stsName, labels)
		if err != nil {
			return err
		}
		if len(pods) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for pods of %s/%s to terminate", namespace, stsName)
		}
		if err := sleepWithContext(ctx, stickyRemapPollInterval); err != nil {
			return err
		}
	}
}

func (r *TonNodeReconciler) waitPodScheduledOnExpectedNode(
	ctx context.Context,
	namespace string,
	podName string,
	expectedNode string,
	timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)
	for {
		pod := &corev1.Pod{}
		err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: podName}, pod)
		if err == nil {
			if pod.DeletionTimestamp == nil {
				nodeName := strings.TrimSpace(pod.Spec.NodeName)
				if nodeName == expectedNode {
					return nil
				}
				if nodeName != "" {
					return fmt.Errorf("pod %s/%s scheduled on %s, expected %s", namespace, podName, nodeName, expectedNode)
				}
			}
		} else if !apierrors.IsNotFound(err) {
			return err
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for pod %s/%s to schedule on %s", namespace, podName, expectedNode)
		}
		if err := sleepWithContext(ctx, stickyRemapPollInterval); err != nil {
			return err
		}
	}
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *TonNodeReconciler) desiredPodTemplate(
	tonNode *tonv1alpha1.TonNode,
	labels map[string]string,
	publicIP corev1.EnvVar,
	stickyNodeHostnames []string,
) corev1.PodTemplateSpec {
	env := mergeEnvVars(defaultTonEnv(tonNode, publicIP), tonNode.Spec.Env)
	if verifiedRuntimeEnabled(tonNode) {
		env = mergeEnvVars(env, verifiedTonArtifactEnv(tonNode))
	}
	if keyManagementEnabled(tonNode) {
		// Generic Python/cloud-tool scratch must not escape the checked RAM
		// mount through a user-supplied TMPDIR or SDK configuration directory.
		env = mergeEnvVars(env, []corev1.EnvVar{{Name: "TMPDIR", Value: "/tmp"}, {Name: "CLOUDSDK_CONFIG", Value: "/tmp/gcloud"}})
	}
	containerPorts := []corev1.ContainerPort{
		{
			Name:          "validator-udp",
			ContainerPort: desiredValidatorPort(tonNode),
			Protocol:      corev1.ProtocolUDP,
		},
		{
			Name:          "quic-udp",
			ContainerPort: desiredQuicPort(tonNode),
			Protocol:      corev1.ProtocolUDP,
		},
		{
			Name:          "liteserver-tcp",
			ContainerPort: desiredLiteServerPort(tonNode),
			Protocol:      corev1.ProtocolTCP,
		},
		{
			Name:          "console-tcp",
			ContainerPort: desiredConsolePort(tonNode),
			Protocol:      corev1.ProtocolTCP,
		},
	}
	if exporterPort, ok := desiredExporterPortFromEnv(env); ok {
		containerPorts = appendExporterContainerPort(containerPorts, exporterPort)
	}
	if hostPortsEnabled(tonNode) {
		for i := range containerPorts {
			if containerPorts[i].Name == "console-tcp" ||
				(dmzRoutingEnabled(tonNode) && containerPorts[i].Protocol == corev1.ProtocolUDP) {
				continue
			}
			containerPorts[i].HostPort = containerPorts[i].ContainerPort
		}
	}

	volumeMounts := []corev1.VolumeMount{
		{Name: tonWorkClaimName, MountPath: "/var/ton-work"},
		{Name: tonArtifactsVolume, MountPath: "/ton-artifacts", ReadOnly: true},
	}
	if keyManagementEnabled(tonNode) {
		volumeMounts = append(volumeMounts,
			corev1.VolumeMount{Name: controllerTmpfsVolume, MountPath: "/var/ton-work/controller"},
			corev1.VolumeMount{Name: keysTmpfsVolume, MountPath: "/var/ton-work/keys"},
			corev1.VolumeMount{Name: walletsTmpfsVolume, MountPath: controllerWalletsPath},
			corev1.VolumeMount{Name: keyringTmpfsVolume, MountPath: "/var/ton-work/db/keyring"},
			corev1.VolumeMount{Name: secretScratchVolume, MountPath: "/tmp"},
			corev1.VolumeMount{Name: runtimeRunVolume, MountPath: "/run"},
		)
		if !verifiedRuntimeEnabled(tonNode) {
			volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: keyBundleClaim, MountPath: keyBundleMountPath})
		}
	}

	container := corev1.Container{
		Name:                     tonContainerName,
		Image:                    desiredImage(tonNode),
		ImagePullPolicy:          desiredImagePullPolicy(tonNode),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Env:                      env,
		Resources:                desiredResources(tonNode),
		Ports:                    containerPorts,
		VolumeMounts:             volumeMounts,
		ReadinessProbe:           desiredRuntimeReadinessProbe(),
		SecurityContext:          desiredRuntimeContainerSecurity(tonNode),
	}
	if len(tonNode.Spec.Args) > 0 {
		container.Args = append([]string{"run"}, tonNode.Spec.Args...)
	}
	if holdOnFailureEnabled(tonNode) {
		container.Command = []string{"bash", "-c"}
		container.Args = append([]string{holdOnFailureEntrypointScript, "mytonctrl", "run"}, tonNode.Spec.Args...)
	}

	podSpec := corev1.PodSpec{
		NodeSelector:                  desiredNodeSelector(tonNode),
		Affinity:                      requiredPodAntiAffinity(labels, stickyNodeHostnames),
		TerminationGracePeriodSeconds: ptr.To[int64](75),
		SecurityContext: &corev1.PodSecurityContext{
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		ServiceAccountName:           validatorServiceAccountName(tonNode),
		AutomountServiceAccountToken: ptr.To(false),
		InitContainers: []corev1.Container{
			desiredPersistentLayoutInitContainer(tonNode),
			desiredTonExporterInitContainer(tonNode),
			desiredTonBinariesInitContainer(tonNode),
		},
		Containers: []corev1.Container{container},
		Volumes: []corev1.Volume{
			{Name: tonExporterVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: tonArtifactsVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
	if keyManagementEnabled(tonNode) {
		podSpec.Volumes = append(podSpec.Volumes, desiredSecretMemoryVolumes(tonNode)...)
		podSpec.TerminationGracePeriodSeconds = ptr.To[int64](120)
		podSpec.Volumes = append(podSpec.Volumes,
			corev1.Volume{
				Name: keysTmpfsVolume,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{
						Medium:    corev1.StorageMediumMemory,
						SizeLimit: ptr.To(parseQuantityOrDefault(desiredKeysTmpfsSize(tonNode), defaultKeysTmpfsSize)),
					},
				},
			},
			corev1.Volume{
				Name: walletsTmpfsVolume,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{
						Medium:    corev1.StorageMediumMemory,
						SizeLimit: ptr.To(parseQuantityOrDefault(desiredWalletsTmpfsSize(tonNode), defaultWalletsTmpfsSize)),
					},
				},
			},
		)
		keyRestore := desiredKeyRestoreInitContainer(tonNode)
		keyBackup := desiredKeyBackupSidecar(tonNode)
		configureKeyAgentWorkloadIdentity(tonNode, &podSpec, &keyRestore, &keyBackup)
		podSpec.InitContainers = append(podSpec.InitContainers, keyRestore)
		podSpec.Containers = append(podSpec.Containers, keyBackup)
		configureKeyBundleReadiness(tonNode, &podSpec)
		podSpec.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{Command: []string{"sh", "-ec", "ulimit -c 0; systemctl stop mytoncore validator || true\ndate -u > /tmp/key-runtime.quiesced\n" + requestSecretCheckpointScript}},
		}}
		// Prevent process core files from spilling private memory onto the work PVC.
		if !holdOnFailureEnabled(tonNode) {
			podSpec.Containers[0].Command = []string{"sh", "-ec", "ulimit -c 0; rm -f /tmp/key-runtime.quiesced /tmp/key-backup.shutdown.done; exec /opt/mytonctrl/venv/bin/python /usr/local/lib/mytonctrl/entrypoint.py \"$@\"", "mytonctrl"}
			podSpec.Containers[0].Args = append([]string{"run"}, tonNode.Spec.Args...)
		} else {
			podSpec.Containers[0].Args[0] = "rm -f /tmp/key-runtime.quiesced /tmp/key-backup.shutdown.done; " + podSpec.Containers[0].Args[0]
		}
	}

	if tonNode.Spec.ConfigRef != nil {
		podSpec.InitContainers = append(podSpec.InitContainers, corev1.Container{
			Name:                     "bootstrap-config",
			Image:                    "busybox:1.36",
			ImagePullPolicy:          corev1.PullIfNotPresent,
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			SecurityContext:          runtimeRootHelperSecurity("DAC_OVERRIDE"),
			Command: []string{
				"sh",
				"-c",
				"mkdir -p /var/ton-work/db; if [ -f /bootstrap/config.json ] && [ ! -f /var/ton-work/db/config.json ]; then cp /bootstrap/config.json /var/ton-work/db/config.json; fi",
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: bootstrapConfigVolume, MountPath: bootstrapConfigMountPath, ReadOnly: true},
				{Name: tonWorkClaimName, MountPath: "/var/ton-work"},
			},
		})
		if keyManagementEnabled(tonNode) {
			podSpec.InitContainers[len(podSpec.InitContainers)-1].VolumeMounts = append(
				podSpec.InitContainers[len(podSpec.InitContainers)-1].VolumeMounts,
				corev1.VolumeMount{Name: secretScratchVolume, MountPath: "/tmp"})
		}
		podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
			Name: bootstrapConfigVolume,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: tonNode.Spec.ConfigRef.Name,
					Items: []corev1.KeyToPath{
						{Key: configSecretKey, Path: configSecretKey},
					},
					Optional: ptr.To(false),
				},
			},
		})
	}
	if keyManagementEnabled(tonNode) {
		// The recovery request survives Pod replacement on the bundle PVC.
		// Restore identity/configuration first, then seed a fresh database before
		// either validator or MyTonCore can start. Ordinary starts return at once.
		podSpec.InitContainers = append(podSpec.InitContainers, desiredRestoreNodeBootstrapInitContainer(container))
	}
	if verifiedRuntimeEnabled(tonNode) {
		configureVerifiedRuntimeHelpers(tonNode, &podSpec)
	}

	configureJemallocProfiling(tonNode, &podSpec.Containers[0])
	configureDMZRuntime(tonNode, &podSpec.Containers[0])
	metadata := metav1.ObjectMeta{Labels: labels}
	if dmzRoutingEnabled(tonNode) {
		metadata.Annotations = map[string]string{
			dmzPublicIPAnnotation: tonNode.Annotations[dmzPublicIPAnnotation],
			dmzPortsAnnotation:    tonNode.Annotations[dmzPortsAnnotation],
		}
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metadata,
		Spec:       podSpec,
	}
}

func desiredVolumeClaims(
	tonNode *tonv1alpha1.TonNode,
	storageClassName *string,
) []corev1.PersistentVolumeClaim {
	labels := labelsForTonNode(tonNode)
	accessModes := tonNode.Spec.Storage.AccessModes
	if len(accessModes) == 0 {
		accessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}

	tonWorkSize := parseQuantityOrDefault(tonNode.Spec.Storage.TonWorkSize, defaultTonWorkSize)
	tonSourceSize := parseQuantityOrDefault(tonNode.Spec.Storage.TonSourceSize, defaultTonSourceSize)
	myTonCoreSize := parseQuantityOrDefault(tonNode.Spec.Storage.MyTonCoreSize, defaultMyTonCoreSize)
	myTonCtrlSize := parseQuantityOrDefault(tonNode.Spec.Storage.MyTonCtrlSize, defaultMyTonCtrlSize)

	claims := []corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{Name: tonWorkClaimName, Labels: labels},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      accessModes,
				StorageClassName: storageClassName,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: tonWorkSize,
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: tonSourceClaim, Labels: labels},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      accessModes,
				StorageClassName: storageClassName,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: tonSourceSize,
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: myTonCoreClaim, Labels: labels},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      accessModes,
				StorageClassName: storageClassName,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: myTonCoreSize,
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: myTonCtrlClaim, Labels: labels},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      accessModes,
				StorageClassName: storageClassName,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: myTonCtrlSize,
					},
				},
			},
		},
	}

	if !keyManagementEnabled(tonNode) {
		return claims
	}

	keyAccessModes := desiredKeyBundleAccessModes(tonNode)
	keyStorageClassName := desiredKeyBundleStorageClassName(tonNode, storageClassName)
	keyBundleSize := parseQuantityOrDefault(desiredKeyBundlePVCSize(tonNode), defaultKeyBundlePVCSize)
	claims = append(claims, corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: keyBundleClaim, Labels: labels},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      keyAccessModes,
			StorageClassName: keyStorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: keyBundleSize,
				},
			},
		},
	})

	return claims
}

func keyManagementEnabled(tonNode *tonv1alpha1.TonNode) bool {
	return tonNode.Spec.KeyManagement != nil && tonNode.Spec.KeyManagement.Enabled
}

func validateKeyManagementSpec(tonNode *tonv1alpha1.TonNode) string {
	if !keyManagementEnabled(tonNode) {
		return ""
	}

	keySpec := tonNode.Spec.KeyManagement
	if keySpec.CredentialsSecretRef == nil || strings.TrimSpace(keySpec.CredentialsSecretRef.Name) == "" {
		return "spec.keyManagement.credentialsSecretRef.name is required when key management is enabled"
	}

	switch desiredKeyProvider(tonNode) {
	case "vault":
		if keySpec.WorkloadIdentityAudience != "" {
			return "spec.keyManagement.workloadIdentityAudience requires provider=kms"
		}
		if strings.TrimSpace(desiredVaultTransitKey(tonNode)) == "" {
			return "spec.keyManagement.vaultTransitKey is required for provider=vault"
		}
	case "kms":
		if strings.TrimSpace(desiredKMSKeyID(tonNode)) == "" {
			return "spec.keyManagement.kmsKeyID is required for provider=kms"
		}
		switch desiredKMSVendor(tonNode) {
		case "aws":
			if keySpec.WorkloadIdentityAudience != "" && keySpec.WorkloadIdentityAudience != awsWorkloadIdentityAudience {
				return "spec.keyManagement.workloadIdentityAudience must be sts.amazonaws.com for kmsVendor=aws"
			}
		case kmsVendorGCP:
			if keySpec.WorkloadIdentityAudience != "" && !gcpWorkloadIdentityAudience.MatchString(keySpec.WorkloadIdentityAudience) {
				return "spec.keyManagement.workloadIdentityAudience must be a Google Cloud workload identity pool provider URL for kmsVendor=gcp"
			}
		default:
			return "spec.keyManagement.kmsVendor must be aws or gcp for provider=kms"
		}
	default:
		return "spec.keyManagement.provider must be vault or kms"
	}

	return ""
}

func desiredKeyProvider(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return defaultKeyProvider
	}
	if provider := strings.TrimSpace(tonNode.Spec.KeyManagement.Provider); provider != "" {
		return strings.ToLower(provider)
	}
	return defaultKeyProvider
}

func desiredVaultTransitKey(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return ""
	}
	return strings.TrimSpace(tonNode.Spec.KeyManagement.VaultTransitKey)
}

func desiredKMSKeyID(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return ""
	}
	return strings.TrimSpace(tonNode.Spec.KeyManagement.KMSKeyID)
}

func desiredKMSVendor(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(tonNode.Spec.KeyManagement.KMSVendor))
}

func desiredKeyAgentImage(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return desiredImage(tonNode)
	}
	if image := strings.TrimSpace(tonNode.Spec.KeyManagement.Agent.Image); image != "" {
		return pinnedMyTonCtrlImage(image)
	}
	return desiredImage(tonNode)
}

func desiredKeyAgentImagePullPolicy(tonNode *tonv1alpha1.TonNode) corev1.PullPolicy {
	if imagePinnedByDigest(desiredKeyAgentImage(tonNode)) {
		return corev1.PullIfNotPresent
	}
	return corev1.PullAlways
}

func desiredKeyAgentResources(tonNode *tonv1alpha1.TonNode) corev1.ResourceRequirements {
	if tonNode.Spec.KeyManagement == nil {
		return corev1.ResourceRequirements{}
	}
	return tonNode.Spec.KeyManagement.Agent.Resources
}

func desiredKeysTmpfsSize(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return defaultKeysTmpfsSize
	}
	size := strings.TrimSpace(tonNode.Spec.KeyManagement.InMemory.KeysSizeLimit)
	if size == "" {
		return defaultKeysTmpfsSize
	}
	return size
}

func desiredWalletsTmpfsSize(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return defaultWalletsTmpfsSize
	}
	size := strings.TrimSpace(tonNode.Spec.KeyManagement.InMemory.WalletsSizeLimit)
	if size == "" {
		return defaultWalletsTmpfsSize
	}
	return size
}

func desiredKeyBundlePVCSize(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return defaultKeyBundlePVCSize
	}
	size := strings.TrimSpace(tonNode.Spec.KeyManagement.EncryptedBundle.PVCSize)
	if size == "" {
		return defaultKeyBundlePVCSize
	}
	return size
}

func desiredKeyBundleStorageClassName(
	tonNode *tonv1alpha1.TonNode,
	defaultStorageClassName *string,
) *string {
	if tonNode.Spec.KeyManagement == nil || tonNode.Spec.KeyManagement.EncryptedBundle.StorageClassName == nil {
		return defaultStorageClassName
	}
	name := strings.TrimSpace(*tonNode.Spec.KeyManagement.EncryptedBundle.StorageClassName)
	if name == "" {
		return defaultStorageClassName
	}
	return &name
}

func desiredKeyBundleAccessModes(tonNode *tonv1alpha1.TonNode) []corev1.PersistentVolumeAccessMode {
	if tonNode.Spec.KeyManagement == nil || len(tonNode.Spec.KeyManagement.EncryptedBundle.AccessModes) == 0 {
		return []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
	return tonNode.Spec.KeyManagement.EncryptedBundle.AccessModes
}

func desiredKeyBundleFileName(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return defaultKeyBundleFileName
	}
	name := strings.TrimSpace(tonNode.Spec.KeyManagement.EncryptedBundle.FileName)
	if name == "" {
		return defaultKeyBundleFileName
	}
	return name
}

func desiredKeyBundleMetaFileName(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil {
		return defaultKeyBundleMetaFileName
	}
	name := strings.TrimSpace(tonNode.Spec.KeyManagement.EncryptedBundle.MetaFileName)
	if name == "" {
		return defaultKeyBundleMetaFileName
	}
	return name
}

func desiredKeyAgentSecretName(tonNode *tonv1alpha1.TonNode) string {
	if tonNode.Spec.KeyManagement == nil || tonNode.Spec.KeyManagement.CredentialsSecretRef == nil {
		return ""
	}
	return strings.TrimSpace(tonNode.Spec.KeyManagement.CredentialsSecretRef.Name)
}

func desiredKeyAgentEnvFrom(tonNode *tonv1alpha1.TonNode) []corev1.EnvFromSource {
	secretName := desiredKeyAgentSecretName(tonNode)
	if secretName == "" {
		return nil
	}
	return []corev1.EnvFromSource{
		{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Optional:             ptr.To(false),
			},
		},
	}
}

func desiredKeyAgentEnv(tonNode *tonv1alpha1.TonNode) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "KEY_PROVIDER", Value: desiredKeyProvider(tonNode)},
		{Name: "KEY_BUNDLE_FILE", Value: desiredKeyBundleFileName(tonNode)},
		{Name: "KEY_BUNDLE_META_FILE", Value: desiredKeyBundleMetaFileName(tonNode)},
		{Name: "TMPDIR", Value: "/tmp"},
		{Name: "CLOUDSDK_CONFIG", Value: "/tmp/gcloud"},
	}
	if value := desiredVaultTransitKey(tonNode); value != "" {
		env = append(env, corev1.EnvVar{Name: "VAULT_TRANSIT_KEY", Value: value})
	}
	if value := desiredKMSKeyID(tonNode); value != "" {
		env = append(env, corev1.EnvVar{Name: "KMS_KEY_ID", Value: value})
	}
	if value := desiredKMSVendor(tonNode); value != "" {
		env = append(env, corev1.EnvVar{Name: "KMS_VENDOR", Value: value})
	}
	return env
}

func desiredKeyAgentVolumeMounts() []corev1.VolumeMount {
	return []corev1.VolumeMount{
		{Name: tonWorkClaimName, MountPath: "/var/ton-work"},
		{Name: controllerTmpfsVolume, MountPath: "/var/ton-work/controller"},
		{Name: keysTmpfsVolume, MountPath: "/var/ton-work/keys"},
		{Name: walletsTmpfsVolume, MountPath: controllerWalletsPath},
		{Name: keyringTmpfsVolume, MountPath: "/var/ton-work/db/keyring"},
		{Name: secretScratchVolume, MountPath: "/tmp"},
		{Name: keyBundleClaim, MountPath: keyBundleMountPath},
	}
}

func desiredPersistentLayoutInitContainer(tonNode *tonv1alpha1.TonNode) corev1.Container {
	container := corev1.Container{
		Name:                     persistentLayoutInitName,
		Image:                    desiredImage(tonNode),
		ImagePullPolicy:          desiredImagePullPolicy(tonNode),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Command:                  []string{"sh", "-ec", persistentLayoutScript},
		Resources:                desiredKeyAgentResources(tonNode),
		SecurityContext:          runtimeRootHelperSecurity("DAC_OVERRIDE"),
		VolumeMounts: []corev1.VolumeMount{
			{Name: tonWorkClaimName, MountPath: "/mnt/ton-work"},
			{Name: tonSourceClaim, MountPath: "/mnt/ton-src"},
			{Name: myTonCoreClaim, MountPath: "/mnt/mytoncore"},
			{Name: myTonCtrlClaim, MountPath: "/mnt/mytonctrl"},
		},
	}
	if keyManagementEnabled(tonNode) {
		container.Env = []corev1.EnvVar{
			{Name: "KEY_BUNDLE_FILE", Value: desiredKeyBundleFileName(tonNode)},
			{Name: "KEY_BUNDLE_META_FILE", Value: desiredKeyBundleMetaFileName(tonNode)},
		}
		container.VolumeMounts = append(container.VolumeMounts,
			corev1.VolumeMount{Name: keyBundleClaim, MountPath: "/mnt/keybundle", ReadOnly: true},
		)
	}
	return container
}

func desiredKeyRestoreInitContainer(tonNode *tonv1alpha1.TonNode) corev1.Container {
	return corev1.Container{
		Name:                     keyRestoreContainerName,
		Image:                    desiredKeyAgentImage(tonNode),
		ImagePullPolicy:          desiredKeyAgentImagePullPolicy(tonNode),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Command:                  []string{"sh", "-ec", keyMigrationPrepareScript + keyRestoreScript + keyMigrationCleanupScript},
		Env:                      desiredKeyAgentEnv(tonNode),
		EnvFrom:                  desiredKeyAgentEnvFrom(tonNode),
		Resources:                desiredKeyAgentResources(tonNode),
		SecurityContext:          runtimeRootHelperSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER"),
		VolumeMounts: append(desiredKeyAgentVolumeMounts(),
			corev1.VolumeMount{Name: tonWorkClaimName, MountPath: "/mnt/ton-work"}),
	}
}

func desiredKeyBackupSidecar(tonNode *tonv1alpha1.TonNode) corev1.Container {
	return corev1.Container{
		Name:                     "key-backup",
		Image:                    desiredKeyAgentImage(tonNode),
		ImagePullPolicy:          desiredKeyAgentImagePullPolicy(tonNode),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Command:                  []string{"sh", "-ec", keyBackupScript},
		Env:                      desiredKeyAgentEnv(tonNode),
		EnvFrom:                  desiredKeyAgentEnvFrom(tonNode),
		Resources:                desiredKeyAgentResources(tonNode),
		SecurityContext:          runtimeRootHelperSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER"),
		VolumeMounts:             desiredKeyAgentVolumeMounts(),
		Lifecycle: &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{Command: []string{"sh", "-ec", keyBundlePublicationScript + keyMemoryGuardScript + keyBackupFunctionsScript + `
# Regular containers have no guaranteed shutdown order. Keep the backup
# process alive while the main preStop stops its writers, then flush once.
for attempt in $(seq 1 80); do
  [ ! -f /tmp/key-runtime.quiesced ] || break
  sleep 1
done
perform_backup allow-initializing
publish_checkpoint_signal /tmp/key-backup.shutdown.done "$(date -u)"
`}},
		}},
	}
}

// The encrypted pair is published with a durable rollback journal. Retain the
// previous pair until both replacements have reached the PVC, so a failure or
// interrupted sidecar cannot strand ciphertext with the wrong wrapped key.
const keyBundlePublicationScript = `
recover_key_bundle_publication() {
  publication_dir="${BUNDLE_DIR}/.backup-publish"
  [ -d "$publication_dir" ] || return 0
  if [ -f "$publication_dir/rollback-required" ]; then
    for component in bundle meta; do
      if [ ! -f "$publication_dir/previous.$component" ] \
        && [ ! -f "$publication_dir/previous.$component.absent" ]; then
        echo "encrypted key bundle recovery journal is incomplete; existing files were preserved" >&2
        return 1
      fi
    done
    for component in bundle meta; do
      case "$component" in
        bundle) publication_target="$BUNDLE_FILE" ;;
        meta) publication_target="$META_FILE" ;;
      esac
      if [ -f "$publication_dir/previous.$component" ]; then
        cp "$publication_dir/previous.$component" "$publication_dir/restore.$component" \
          && mv -f "$publication_dir/restore.$component" "$publication_target" || return 1
      elif [ -f "$publication_dir/previous.$component.absent" ]; then
        rm -f "$publication_target" || return 1
      fi
    done
    sync || return 1
    rm -f "$publication_dir/rollback-required" && sync || return 1
    echo "recovered interrupted encrypted key bundle publication"
  fi
  rm -rf "$publication_dir" || return 1
}

publish_key_bundle() {
  publication_source="$1"
  recover_key_bundle_publication || return 1
  publication_dir="${BUNDLE_DIR}/.backup-publish"
  mkdir "$publication_dir" || return 1
  cp "$publication_source/bundle.enc" "$publication_dir/new.bundle" \
    && cp "$publication_source/bundle.meta" "$publication_dir/new.meta" || return 1
  if [ -e "$BUNDLE_FILE" ]; then
    cp "$BUNDLE_FILE" "$publication_dir/previous.bundle" || return 1
  else
    : > "$publication_dir/previous.bundle.absent" || return 1
  fi
  if [ -e "$META_FILE" ]; then
    cp "$META_FILE" "$publication_dir/previous.meta" || return 1
  else
    : > "$publication_dir/previous.meta.absent" || return 1
  fi
  # Only encrypted bytes touch the PVC. Plaintext staging stays in /tmp.
  chmod 600 "$publication_dir"/* && sync || return 1
  : > "$publication_dir/rollback-required" || return 1
  sync || return 1
  if ! { mv -f "$publication_dir/new.bundle" "$BUNDLE_FILE" \
    && mv -f "$publication_dir/new.meta" "$META_FILE" && sync; }; then
    recover_key_bundle_publication || return 1
    return 1
  fi
  rm -f "$publication_dir/rollback-required" && sync || return 1
  rm -rf "$publication_dir" || return 1
}
`

const keyRestoreScript = keyBundlePublicationScript + keyMemoryGuardScript + `
set -eu
umask 077

KEYS_DIR="/var/ton-work/keys"
CONTROLLER_DIR="/var/ton-work/controller"
MYTONCORE_DIR="${CONTROLLER_DIR}/mytoncore"
MYTONCTRL_DIR="${CONTROLLER_DIR}/mytonctrl"
WALLETS_DIR="${MYTONCORE_DIR}/wallets"
TON_DB_DIR="/var/ton-work/db"
DB_CONFIG_FILE="${TON_DB_DIR}/config.json"
DB_KEYRING_DIR="${TON_DB_DIR}/keyring"
SYSTEMD_UNITS_DIR="${CONTROLLER_DIR}/services"
MTC_DONE_FILE="${CONTROLLER_DIR}/initialized.json"
BUNDLE_DIR="/var/ton-key-bundle"
BUNDLE_FILE="${BUNDLE_DIR}/${KEY_BUNDLE_FILE}"
META_FILE="${BUNDLE_DIR}/${KEY_BUNDLE_META_FILE}"
FORCE_RESTORE_FILE="${BUNDLE_DIR}/.restore-controller-state"

need_bin() {
  command -v "$1" >/dev/null 2>&1 || {
    echo "missing required binary: $1" >&2
    exit 1
  }
}

read_meta_value() {
  key="$1"
  awk -F= -v wanted="$key" '$1 == wanted {print substr($0, index($0, "=") + 1); exit}' "$META_FILE"
}

` + keyUnwrapScript + `

fix_validator_ownership() {
  if ! command -v id >/dev/null 2>&1; then
    return 0
  fi
  if ! id -u validator >/dev/null 2>&1; then
    return 0
  fi

  chown -R validator:validator "$KEYS_DIR" "$DB_KEYRING_DIR" || true
  chown validator:validator "$DB_CONFIG_FILE" || true
}

dir_has_payload() {
  dir="$1"
  [ -d "$dir" ] || return 1
  [ -n "$(find "$dir" -mindepth 1 ! -name 'lost+found' -print -quit)" ]
}

bundle_has_complete_bootstrap() {
  unpacked_dir="$1"
  [ -s "$unpacked_dir/tondb/config.json" ] || return 1
  [ -s "$unpacked_dir/controller/initialized.json" ] || return 1
  [ -s "$unpacked_dir/controller/mytoncore/mytoncore.db" ] || return 1
  [ -s "$unpacked_dir/controller/services/validator.service" ] || return 1
  [ -s "$unpacked_dir/controller/services/mytoncore.service" ] || return 1
}

current_bootstrap_complete() {
  [ -s "$DB_CONFIG_FILE" ] || return 1
  [ -s "$MTC_DONE_FILE" ] || return 1
  [ -s "$MYTONCORE_DIR/mytoncore.db" ] || return 1
  [ -s "$SYSTEMD_UNITS_DIR/validator.service" ] || return 1
  [ -s "$SYSTEMD_UNITS_DIR/mytoncore.service" ] || return 1
}

need_bin tar
need_bin openssl
need_bin base64
mkdir -p "$KEYS_DIR" "$WALLETS_DIR" "$MYTONCORE_DIR" "$MYTONCTRL_DIR" "$TON_DB_DIR" "$BUNDLE_DIR"
recover_key_bundle_publication

if [ ! -s "$BUNDLE_FILE" ] || [ ! -s "$META_FILE" ]; then
  if [ -f "$FORCE_RESTORE_FILE" ] || [ -s "$DB_CONFIG_FILE" ]; then
    echo "explicit key restore requested but encrypted bundle files are missing; node state was preserved" >&2
    exit 1
  fi
  echo "no encrypted key bundle found; continuing without key restore"
  exit 0
fi

wrapped_key="$(read_meta_value wrapped_key)"
if [ -z "$wrapped_key" ]; then
  echo "key bundle metadata missing wrapped_key" >&2
  exit 1
fi

DATA_KEY_B64="$(unwrap_data_key "$wrapped_key")"
if [ -z "$DATA_KEY_B64" ]; then
  echo "failed to unwrap data key" >&2
  exit 1
fi
export DATA_KEY_B64

work_dir="$(mktemp -d /tmp/kubeton-keys.XXXXXX)"
trap 'rm -rf "$work_dir"' EXIT

openssl enc -d -aes-256-cbc -pbkdf2 -md sha256 \
  -pass env:DATA_KEY_B64 \
  -in "$BUNDLE_FILE" \
  -out "$work_dir/bundle.tar.gz"

` + validateKeyArchiveScript + `
validate_key_archive "$work_dir/bundle.tar.gz"
mkdir -p "$work_dir/unpacked"
tar -xzf "$work_dir/bundle.tar.gz" -C "$work_dir/unpacked"

if [ "$(read_meta_value bootstrap_state)" = initializing ] \
  && [ -f "$work_dir/unpacked/controller/.initializing" ] && [ ! -f "$FORCE_RESTORE_FILE" ]; then
  echo "Restoring encrypted interrupted-initialization checkpoint"
elif ! bundle_has_complete_bootstrap "$work_dir/unpacked"; then
  echo "encrypted key bundle lacks complete MyTonCtrl controller state; legacy ton-docker-ctrl bundles require migration with a native MyTonCtrl backup. Existing bundle and node state were preserved." >&2
  exit 1
fi

if [ -f "$FORCE_RESTORE_FILE" ]; then
  # Only kubeton's explicit restore workflow writes this durable request.
  # Preserve mountpoints while replacing their contents during the init phase.
  find "$KEYS_DIR" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  find "$WALLETS_DIR" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  find "$MYTONCORE_DIR" -mindepth 1 -maxdepth 1 ! -name wallets -exec rm -rf {} +
  find "$CONTROLLER_DIR" -mindepth 1 -maxdepth 1 ! -name mytoncore ! -name .container.lock -exec rm -rf {} +
  rm -f "$DB_CONFIG_FILE"
  find "$DB_KEYRING_DIR" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
fi

if [ -d "$work_dir/unpacked/keys" ]; then
  cp -a "$work_dir/unpacked/keys/." "$KEYS_DIR/"
fi
# Existing committed settings and interrupted installation checkpoints are
# authoritative. Restore only the tmpfs payload on an ordinary Pod restart.
restore_controller=false
if [ -f "$FORCE_RESTORE_FILE" ] \
  || { ! current_bootstrap_complete && [ ! -f "$CONTROLLER_DIR/.initializing" ]; }; then
  restore_controller=true
  cp -a "$work_dir/unpacked/controller/." "$CONTROLLER_DIR/"
fi
if [ -d "$work_dir/unpacked/controller/mytoncore/wallets" ]; then
  cp -a "$work_dir/unpacked/controller/mytoncore/wallets/." "$WALLETS_DIR/"
fi
if [ "${_KEY_MIGRATION_SEED:-0}" != 1 ] && [ -s "$work_dir/unpacked/tondb/config.json" ] \
  && { [ ! -s "$DB_CONFIG_FILE" ] || [ "$restore_controller" = true ]; }; then
  cp -a "$work_dir/unpacked/tondb/config.json" "$DB_CONFIG_FILE"
fi
if [ -d "$work_dir/unpacked/tondb/keyring" ]; then
  mkdir -p "$DB_KEYRING_DIR"
  cp -a "$work_dir/unpacked/tondb/keyring/." "$DB_KEYRING_DIR/"
fi

chmod 700 "$KEYS_DIR" "$MYTONCORE_DIR" "$MYTONCTRL_DIR" "$WALLETS_DIR" || true
chmod 700 "$DB_KEYRING_DIR" || true
chmod 700 "$SYSTEMD_UNITS_DIR" || true
chmod 600 "$DB_CONFIG_FILE" || true
chmod 600 "$MTC_DONE_FILE" || true
chmod 600 "$KEYS_DIR/client" "$KEYS_DIR/client.pub" "$KEYS_DIR/server.pub" "$KEYS_DIR/liteserver.pub" 2>/dev/null || true
fix_validator_ownership
rm -f "$FORCE_RESTORE_FILE"
echo "encrypted key bundle restored"
`

const keyBackupFunctionsScript = keyUnwrapScript + secretStateFingerprintScript + validateKeyArchiveScript + `
set -eu
umask 077

KEYS_DIR="/var/ton-work/keys"
CONTROLLER_DIR="/var/ton-work/controller"
MYTONCORE_DIR="${CONTROLLER_DIR}/mytoncore"
MYTONCTRL_DIR="${CONTROLLER_DIR}/mytonctrl"
WALLETS_DIR="${MYTONCORE_DIR}/wallets"
TON_DB_DIR="/var/ton-work/db"
DB_CONFIG_FILE="${TON_DB_DIR}/config.json"
DB_KEYRING_DIR="${TON_DB_DIR}/keyring"
SYSTEMD_UNITS_DIR="${CONTROLLER_DIR}/services"
MTC_DONE_FILE="${CONTROLLER_DIR}/initialized.json"
BUNDLE_DIR="/var/ton-key-bundle"
BUNDLE_FILE="${BUNDLE_DIR}/${KEY_BUNDLE_FILE}"
META_FILE="${BUNDLE_DIR}/${KEY_BUNDLE_META_FILE}"
REQUEST_FILE="/tmp/key-backup.request"
DONE_FILE="/tmp/key-backup.done"
FAIL_FILE="/tmp/key-backup.failed"
AUTO_BOOTSTRAP_FLAG="${KEY_AUTO_BOOTSTRAP_BUNDLE:-true}"

publish_checkpoint_signal() (
  target="$1"
  message="$2"
  if is_true "${KUBETON_ROOTLESS_RUNTIME:-false}"; then
    # Publish into shared tmpfs by rename so a link created by the validator
    # cannot redirect a root write.
    signal_file="$(mktemp /tmp/.key-backup-signal.XXXXXX)" || return 1
    if ! { printf '%s\n' "$message" > "$signal_file" \
        && chown 1000:1000 "$signal_file" \
        && mv -fT -- "$signal_file" "$target"; }; then
      rm -f -- "$signal_file"
      return 1
    fi
  else
    printf '%s\n' "$message" > "$target"
  fi
)

need_bin() {
  command -v "$1" >/dev/null 2>&1 || {
    echo "missing required binary: $1" >&2
    exit 1
  }
}

is_true() {
  case "$1" in
    1|true|TRUE|True|yes|YES|Yes|on|ON|On)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

vault_encrypt() {
  data_key_b64="$1"
  need_bin curl
  need_bin jq
  if [ -z "${VAULT_ADDR:-}" ] || [ -z "${VAULT_TOKEN:-}" ] || [ -z "${VAULT_TRANSIT_KEY:-}" ]; then
    echo "vault provider requires VAULT_ADDR, VAULT_TOKEN and VAULT_TRANSIT_KEY" >&2
    return 1
  fi

  plaintext="$(printf '%s' "$data_key_b64" | base64 | tr -d '\n')"
  payload="$(printf '{"plaintext":"%s"}' "$plaintext")"
  if [ -n "${VAULT_NAMESPACE:-}" ]; then
    resp="$(curl -fsS \
      -H "X-Vault-Token: ${VAULT_TOKEN}" \
      -H "X-Vault-Namespace: ${VAULT_NAMESPACE}" \
      -H "Content-Type: application/json" \
      --request POST \
      --data "$payload" \
      "${VAULT_ADDR%/}/v1/transit/encrypt/${VAULT_TRANSIT_KEY}")"
  else
    resp="$(curl -fsS \
      -H "X-Vault-Token: ${VAULT_TOKEN}" \
      -H "Content-Type: application/json" \
      --request POST \
      --data "$payload" \
      "${VAULT_ADDR%/}/v1/transit/encrypt/${VAULT_TRANSIT_KEY}")"
  fi

  printf '%s' "$resp" | jq -r '.data.ciphertext'
}

kms_encrypt() {
  data_key_b64="$1"
  case "${KMS_VENDOR:-}" in
    aws)
      need_bin aws
      if [ -z "${KMS_KEY_ID:-}" ]; then
        echo "kms provider requires KMS_KEY_ID for aws" >&2
        return 1
      fi
      plain_file="$(mktemp)"
      printf '%s' "$data_key_b64" >"$plain_file"
      aws kms encrypt --key-id "$KMS_KEY_ID" --plaintext "fileb://${plain_file}" --query CiphertextBlob --output text \
        || { rm -f "$plain_file"; return 1; }
      rm -f "$plain_file"
      ;;
    gcp)
      need_bin gcloud
      if [ -z "${KMS_PROJECT_ID:-}" ] || [ -z "${KMS_LOCATION:-}" ] || [ -z "${KMS_KEY_RING:-}" ] || [ -z "${KMS_KEY_ID:-}" ]; then
        echo "gcp kms requires KMS_PROJECT_ID, KMS_LOCATION, KMS_KEY_RING and KMS_KEY_ID" >&2
        return 1
      fi
      plain_file="$(mktemp)"
      cipher_file="$(mktemp)"
      printf '%s' "$data_key_b64" >"$plain_file"
      gcloud kms encrypt \
        --project "$KMS_PROJECT_ID" \
        --location "$KMS_LOCATION" \
        --keyring "$KMS_KEY_RING" \
        --key "$KMS_KEY_ID" \
        --plaintext-file "$plain_file" \
        --ciphertext-file "$cipher_file" >/dev/null || { rm -f "$plain_file" "$cipher_file"; return 1; }
      base64 <"$cipher_file" | tr -d '\n'
      rm -f "$plain_file" "$cipher_file"
      ;;
    *)
      echo "unsupported KMS_VENDOR=${KMS_VENDOR:-}" >&2
      return 1
      ;;
  esac
}

wrap_data_key() {
  data_key_b64="$1"
  case "${KEY_PROVIDER:-}" in
    vault)
      vault_encrypt "$data_key_b64"
      ;;
    kms)
      kms_encrypt "$data_key_b64"
      ;;
    *)
      echo "unsupported KEY_PROVIDER=${KEY_PROVIDER:-}" >&2
      return 1
      ;;
  esac
}

dir_has_payload() {
  dir="$1"
  if [ ! -d "$dir" ]; then
    return 1
  fi
  find "$dir" -mindepth 1 ! -name 'lost+found' -print -quit | grep -q .
}

key_material_present() {
  if dir_has_payload "$KEYS_DIR"; then
    return 0
  fi
  if dir_has_payload "$DB_KEYRING_DIR"; then
    return 0
  fi
  return 1
}

complete_bootstrap_present() {
  if [ ! -s "$MTC_DONE_FILE" ]; then
    return 1
  fi
  if [ ! -s "$DB_CONFIG_FILE" ]; then
    return 1
  fi
  if [ ! -s "$MYTONCORE_DIR/mytoncore.db" ] \
    || [ ! -s "$SYSTEMD_UNITS_DIR/validator.service" ] \
    || [ ! -s "$SYSTEMD_UNITS_DIR/mytoncore.service" ]; then
    return 1
  fi
  return 0
}

backup_sources_present() {
  complete_bootstrap_present && key_material_present
}

bundle_present() {
  [ -s "$BUNDLE_FILE" ] && [ -s "$META_FILE" ]
}

auto_backup_ready() {
  backup_sources_present || { [ -f "$CONTROLLER_DIR/.initializing" ] && key_material_present; }
}

perform_backup() {
  need_bin flock
  exec 9>/tmp/key-backup.lock
  flock -w 45 9 || return 1
  backup_status=0
  perform_backup_unlocked "${1:-complete}" || backup_status=$?
  flock -u 9
  return "$backup_status"
}

perform_backup_unlocked() {
  need_bin tar
  need_bin openssl
  need_bin base64
  mkdir -p "$KEYS_DIR" "$WALLETS_DIR" "$MYTONCORE_DIR" "$MYTONCTRL_DIR" "$TON_DB_DIR" "$BUNDLE_DIR" || return 1
  recover_key_bundle_publication || return 1

  bootstrap_state=complete
  if ! backup_sources_present; then
    if [ "${1:-complete}" = allow-initializing ] && auto_backup_ready; then
      bootstrap_state=initializing
    else
    echo "complete bootstrap state not present yet; backup skipped" >&2
    return 1
    fi
  fi

  source_snapshot="$(secret_state_fingerprint)" || return 1
  work_dir="$(mktemp -d /tmp/kubeton-keys.XXXXXX)" || return 1

  # This function is called from an if condition, where POSIX shells disable
  # errexit. Check every mandatory step before publishing any bundle files.
  if ! { mkdir -p "$work_dir/stage/keys" "$work_dir/stage/controller" "$work_dir/stage/tondb" \
    && cp -a "$KEYS_DIR/." "$work_dir/stage/keys/" \
    && cp -a "$CONTROLLER_DIR/." "$work_dir/stage/controller/" \
    && rm -f "$work_dir/stage/controller/.container.lock"; }; then
    rm -rf "$work_dir"
    return 1
  fi
  if [ -s "$DB_CONFIG_FILE" ]; then
    cp -a "$DB_CONFIG_FILE" "$work_dir/stage/tondb/config.json" || { rm -rf "$work_dir"; return 1; }
  fi
  if [ -d "$DB_KEYRING_DIR" ]; then
    cp -a "$DB_KEYRING_DIR" "$work_dir/stage/tondb/keyring" || { rm -rf "$work_dir"; return 1; }
  fi
  tar -czf "$work_dir/bundle.tar.gz" -C "$work_dir/stage" . || { rm -rf "$work_dir"; return 1; }
  validate_key_archive "$work_dir/bundle.tar.gz" || { rm -rf "$work_dir"; return 1; }
  staged_snapshot="$(secret_state_fingerprint "$work_dir/stage/keys" "$work_dir/stage/controller" \
    "$work_dir/stage/tondb/keyring" "$work_dir/stage/tondb/config.json")" || { rm -rf "$work_dir"; return 1; }
  if [ "$staged_snapshot" != "$source_snapshot" ]; then
    echo "secret state changed while copying checkpoint; previous encrypted bundle preserved" >&2
    rm -rf "$work_dir"
    return 1
  fi

  DATA_KEY_B64="$(openssl rand -base64 48)" || { rm -rf "$work_dir"; return 1; }
  export DATA_KEY_B64
  wrapped_key="$(wrap_data_key "$DATA_KEY_B64")" || { unset DATA_KEY_B64; rm -rf "$work_dir"; return 1; }
  if [ -z "$wrapped_key" ]; then
    echo "failed to wrap data key" >&2
    unset DATA_KEY_B64
    rm -rf "$work_dir"
    return 1
  fi

  # Verify the root of trust can decrypt this wrapped key before replacing a
  # previous valid bundle (especially during plaintext-to-memory migration).
  verified_key="$(unwrap_data_key "$wrapped_key")" || { unset DATA_KEY_B64; rm -rf "$work_dir"; return 1; }
  if [ "$verified_key" != "$DATA_KEY_B64" ]; then
    echo "wrapped-key verification failed; previous encrypted bundle preserved" >&2
    unset DATA_KEY_B64 verified_key
    rm -rf "$work_dir"
    return 1
  fi
  unset verified_key

  openssl enc -aes-256-cbc -pbkdf2 -md sha256 \
    -pass env:DATA_KEY_B64 \
    -in "$work_dir/bundle.tar.gz" \
    -out "$work_dir/bundle.enc" || { unset DATA_KEY_B64; rm -rf "$work_dir"; return 1; }

  if ! { openssl enc -d -aes-256-cbc -pbkdf2 -md sha256 -pass env:DATA_KEY_B64 \
      -in "$work_dir/bundle.enc" -out "$work_dir/verified.tar.gz" \
      && cmp -s "$work_dir/bundle.tar.gz" "$work_dir/verified.tar.gz"; }; then
    unset DATA_KEY_B64
    rm -rf "$work_dir"
    return 1
  fi

  {
    echo "provider=${KEY_PROVIDER}"
    echo "wrapped_key=${wrapped_key}"
    echo "algorithm=aes-256-cbc-pbkdf2"
    echo "created_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    echo "bootstrap_state=$bootstrap_state"
  } >"$work_dir/bundle.meta" || { unset DATA_KEY_B64; rm -rf "$work_dir"; return 1; }

  final_snapshot="$(secret_state_fingerprint)" || { unset DATA_KEY_B64; rm -rf "$work_dir"; return 1; }
  if [ "$source_snapshot" != "$final_snapshot" ]; then
    echo "secret state changed during checkpoint; previous encrypted bundle preserved, retry required" >&2
    unset DATA_KEY_B64
    rm -rf "$work_dir"
    return 1
  fi
  publish_key_bundle "$work_dir" || { unset DATA_KEY_B64; rm -rf "$work_dir"; return 1; }
  COMMITTED_FINGERPRINT="$source_snapshot"
  unset DATA_KEY_B64
  rm -rf "$work_dir"
  echo "encrypted key bundle updated"
}

`

const keyBackupScript = keyBundlePublicationScript + keyMemoryGuardScript + keyBackupFunctionsScript + `
mkdir -p "$KEYS_DIR" "$WALLETS_DIR" "$MYTONCORE_DIR" "$TON_DB_DIR" "$BUNDLE_DIR"
mkdir -p /tmp/key-backup.requests /tmp/key-backup.acks
recover_key_bundle_publication
rm -f "$DONE_FILE" "$FAIL_FILE"
echo "encrypted memory-state checkpointing enabled"
auto_backup_retries=0
last_snapshot=""
if is_true "$AUTO_BOOTSTRAP_FLAG"; then
  echo "automatic bootstrap backup mode enabled"
fi

while true; do
  # Capture the batch BEFORE reading state. A request arriving during backup
  # must wait for a later snapshot, never receive an acknowledgement for stale state.
  checkpoint_requests=$(find /tmp/key-backup.requests -mindepth 1 -maxdepth 1 -type f -printf '%f\n')
  if [ -n "$checkpoint_requests" ]; then
    checkpoint_result=failed
    if perform_backup allow-initializing; then
      last_snapshot="$COMMITTED_FINGERPRINT"
      checkpoint_result=ok
    fi
    for request_id in $checkpoint_requests; do
      case "$request_id" in *[!a-f0-9-]*|'') continue;; esac
      publish_checkpoint_signal "/tmp/key-backup.acks/$request_id" "$checkpoint_result"
      rm -f "/tmp/key-backup.requests/$request_id"
    done
  elif [ -f "$REQUEST_FILE" ]; then
    rm -f "$REQUEST_FILE" "$DONE_FILE" "$FAIL_FILE"
    if perform_backup; then
      last_snapshot="$COMMITTED_FINGERPRINT"
      publish_checkpoint_signal "$DONE_FILE" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    else
      publish_checkpoint_signal "$FAIL_FILE" "backup failed at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
    fi
  elif auto_backup_ready && { bundle_present || is_true "$AUTO_BOOTSTRAP_FLAG"; }; then
    current_snapshot="$(secret_state_fingerprint)" || { sleep 2; continue; }
    if [ "$current_snapshot" = "$last_snapshot" ] && bundle_present; then
      sleep 2 &
      wait $!
      continue
    fi
    if perform_backup allow-initializing; then
      auto_backup_retries=0
      last_snapshot="$COMMITTED_FINGERPRINT"
      rm -f "$FAIL_FILE"
      echo "automatic encrypted memory-state checkpoint completed"
    else
      auto_backup_retries=$((auto_backup_retries + 1))
      if [ "$auto_backup_retries" -eq 1 ] || [ $((auto_backup_retries % 30)) -eq 0 ]; then
        echo "automatic bootstrap backup failed; will retry" >&2
      fi
    fi
  fi
  sleep 2 &
  wait $!
done
`

func requiredPodAntiAffinity(labels map[string]string, stickyNodeHostnames []string) *corev1.Affinity {
	affinity := &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app.kubernetes.io/instance": labels["app.kubernetes.io/instance"],
						},
					},
					TopologyKey: "kubernetes.io/hostname",
				},
			},
		},
	}
	if len(stickyNodeHostnames) > 0 {
		affinity.NodeAffinity = &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      "kubernetes.io/hostname",
								Operator: corev1.NodeSelectorOpIn,
								Values:   stickyNodeHostnames,
							},
						},
					},
				},
			},
		}
	}
	return affinity
}

func (r *TonNodeReconciler) desiredStickyNodeHostnames(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	existingAffinity *corev1.Affinity,
	labels map[string]string,
	ordinalNodeMap map[int]string,
	mapTargetReplicas int,
) ([]string, error) {
	// Keep replica placement stable when PUBLIC_IP is auto-derived from host node IP.
	// This avoids drifting to another worker (and public IP) after a restart.
	if !hostPortsEnabled(tonNode) || strings.TrimSpace(tonNode.Spec.Network.PublicIP) != "" {
		return nil, nil
	}

	targetReplicas := mapTargetReplicas
	if targetReplicas < 1 {
		return nil, nil
	}

	activePodsKnown := false
	activePods := false
	hasActiveTonPods := func() (bool, error) {
		if activePodsKnown {
			return activePods, nil
		}
		var pods corev1.PodList
		if err := r.List(ctx, &pods, client.InNamespace(tonNode.Namespace), client.MatchingLabels(labels)); err != nil {
			return false, err
		}
		activePods = hasActivePods(pods.Items)
		activePodsKnown = true
		return activePods, nil
	}

	existing := stickyNodeHostnamesFromAffinity(existingAffinity)
	if len(existing) > 0 {
		var eligibleHostnames []string
		hasActive, err := hasActiveTonPods()
		if err != nil {
			return nil, err
		}
		if !hasActive {
			// During stop/start there are no active pods; refresh stale affinity entries
			// against currently schedulable nodes to avoid deadlocked placement.
			eligibleHostnames, err = r.eligibleStickyNodeHostnames(ctx, tonNode)
			if err != nil {
				return nil, err
			}
			existing = keepEligibleHostnames(existing, eligibleHostnames)
		}

		// Keep existing host affinity stable to avoid automatic rollouts.
		if len(existing) > 0 && targetReplicas <= len(existing) {
			return existing, nil
		}

		ordinalCandidates := stickyHostnamesFromOrdinalMap(ordinalNodeMap, targetReplicas)
		if len(eligibleHostnames) > 0 {
			ordinalCandidates = keepEligibleHostnames(ordinalCandidates, eligibleHostnames)
		}
		if len(existing) == 0 {
			existing = ordinalCandidates
		}
		expanded := appendMissingHostnames(existing, ordinalCandidates, targetReplicas)
		if len(expanded) >= targetReplicas {
			return expanded, nil
		}

		if len(eligibleHostnames) == 0 {
			eligibleHostnames, err = r.eligibleStickyNodeHostnames(ctx, tonNode)
			if err != nil {
				return nil, err
			}
		}
		expanded = appendMissingHostnames(expanded, eligibleHostnames, targetReplicas)
		if len(expanded) >= targetReplicas {
			return expanded, nil
		}
		return existing, nil
	}

	hasActive, err := hasActiveTonPods()
	if err != nil {
		return nil, err
	}
	if hasActive {
		// Do not retrofit sticky affinity after initial launch; that would update the
		// StatefulSet template and trigger a rollout of already-running TON pods.
		return nil, nil
	}

	ordinalCandidates := stickyHostnamesFromOrdinalMap(ordinalNodeMap, targetReplicas)
	if len(ordinalCandidates) >= targetReplicas {
		return ordinalCandidates[:targetReplicas], nil
	}

	eligibleHostnames, err := r.eligibleStickyNodeHostnames(ctx, tonNode)
	if err != nil {
		return nil, err
	}
	if len(ordinalCandidates) == 0 {
		if len(eligibleHostnames) < targetReplicas {
			return nil, nil
		}
		return append([]string(nil), eligibleHostnames[:targetReplicas]...), nil
	}
	expanded := appendMissingHostnames(ordinalCandidates, eligibleHostnames, targetReplicas)
	if len(expanded) < targetReplicas {
		return ordinalCandidates, nil
	}
	return append([]string(nil), expanded[:targetReplicas]...), nil
}

func (r *TonNodeReconciler) eligibleStickyNodeHostnames(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
) ([]string, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, err
	}

	hostnames := make([]string, 0, len(nodes.Items))
	for i := range nodes.Items {
		node := nodes.Items[i]
		if node.Spec.Unschedulable {
			continue
		}
		if !nodeReady(&node) {
			continue
		}
		if nodeHasHardScheduleTaint(&node) {
			continue
		}
		if !labelsMatch(node.Labels, tonNode.Spec.NodeSelector) {
			continue
		}
		hostname := strings.TrimSpace(node.Labels[corev1.LabelHostname])
		if hostname == "" {
			hostname = strings.TrimSpace(node.Name)
		}
		if hostname == "" {
			continue
		}
		hostnames = append(hostnames, hostname)
	}
	return uniqueSortedStrings(hostnames), nil
}

func hasActivePods(pods []corev1.Pod) bool {
	for i := range pods {
		if pods[i].DeletionTimestamp == nil && strings.TrimSpace(pods[i].Spec.NodeName) != "" {
			return true
		}
	}
	return false
}

func (r *TonNodeReconciler) listStatefulSetPods(
	ctx context.Context,
	namespace string,
	stsName string,
	labels map[string]string,
) ([]corev1.Pod, error) {
	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(namespace), client.MatchingLabels(labels)); err != nil {
		return nil, err
	}
	out := make([]corev1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		pod := podList.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		if _, ok := podOrdinalForStatefulSet(stsName, pod.Name); !ok {
			continue
		}
		out = append(out, pod)
	}
	return out, nil
}

func (r *TonNodeReconciler) currentOrdinalNodeMap(
	ctx context.Context,
	namespace string,
	stsName string,
	labels map[string]string,
) (map[int]string, error) {
	pods, err := r.listStatefulSetPods(ctx, namespace, stsName, labels)
	if err != nil {
		return nil, err
	}
	out := make(map[int]string, len(pods))
	for i := range pods {
		ordinal, ok := podOrdinalForStatefulSet(stsName, pods[i].Name)
		if !ok {
			continue
		}
		nodeName := strings.TrimSpace(pods[i].Spec.NodeName)
		if nodeName == "" {
			continue
		}
		out[ordinal] = nodeName
	}
	return out, nil
}

func podOrdinalForStatefulSet(stsName string, podName string) (int, bool) {
	prefix := strings.TrimSpace(stsName) + "-"
	if !strings.HasPrefix(podName, prefix) {
		return 0, false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(podName, prefix))
	if raw == "" {
		return 0, false
	}
	ordinal, err := strconv.Atoi(raw)
	if err != nil || ordinal < 0 {
		return 0, false
	}
	return ordinal, true
}

func labelsMatch(labels map[string]string, selector map[string]string) bool {
	if len(selector) == 0 {
		return true
	}
	for key, value := range selector {
		if labels[key] != value {
			return false
		}
	}
	return true
}

func nodeReady(node *corev1.Node) bool {
	for i := range node.Status.Conditions {
		condition := node.Status.Conditions[i]
		if condition.Type != corev1.NodeReady {
			continue
		}
		return condition.Status == corev1.ConditionTrue
	}
	return false
}

func nodeHasHardScheduleTaint(node *corev1.Node) bool {
	for i := range node.Spec.Taints {
		effect := node.Spec.Taints[i].Effect
		if effect == corev1.TaintEffectNoSchedule || effect == corev1.TaintEffectNoExecute {
			return true
		}
	}
	return false
}

func appendMissingHostnames(existing []string, candidates []string, target int) []string {
	if target < 1 {
		return nil
	}
	out := append([]string(nil), existing...)
	seen := make(map[string]struct{}, len(out))
	for _, hostname := range out {
		seen[hostname] = struct{}{}
	}
	for _, hostname := range candidates {
		if len(out) >= target {
			break
		}
		if _, ok := seen[hostname]; ok {
			continue
		}
		out = append(out, hostname)
		seen[hostname] = struct{}{}
	}
	return out
}

func keepEligibleHostnames(hostnames []string, eligibleHostnames []string) []string {
	if len(hostnames) == 0 || len(eligibleHostnames) == 0 {
		return nil
	}
	eligibleSet := make(map[string]struct{}, len(eligibleHostnames))
	for _, hostname := range eligibleHostnames {
		eligibleSet[strings.TrimSpace(hostname)] = struct{}{}
	}
	out := make([]string, 0, len(hostnames))
	for _, hostname := range hostnames {
		name := strings.TrimSpace(hostname)
		if name == "" {
			continue
		}
		if _, ok := eligibleSet[name]; !ok {
			continue
		}
		out = append(out, name)
	}
	return uniqueSortedStrings(out)
}

func stickyHostnamesFromOrdinalMap(ordinalNodeMap map[int]string, targetReplicas int) []string {
	if targetReplicas < 1 {
		return nil
	}
	nodes, ok := orderedOrdinalNodes(ordinalNodeMap, targetReplicas)
	if !ok {
		return nil
	}
	return uniqueSortedStrings(nodes)
}

func orderedOrdinalNodes(ordinalNodeMap map[int]string, targetReplicas int) ([]string, bool) {
	if targetReplicas < 1 {
		return nil, false
	}
	out := make([]string, 0, targetReplicas)
	for ordinal := 0; ordinal < targetReplicas; ordinal++ {
		nodeName := strings.TrimSpace(ordinalNodeMap[ordinal])
		if nodeName == "" {
			return nil, false
		}
		out = append(out, nodeName)
	}
	return out, true
}

func ordinalNodeMapComplete(ordinalNodeMap map[int]string, targetReplicas int) bool {
	_, ok := orderedOrdinalNodes(ordinalNodeMap, targetReplicas)
	return ok
}

func ordinalNodeMapMatches(expected map[int]string, current map[int]string, targetReplicas int) bool {
	if targetReplicas < 1 {
		return true
	}
	for ordinal := 0; ordinal < targetReplicas; ordinal++ {
		if strings.TrimSpace(expected[ordinal]) != strings.TrimSpace(current[ordinal]) {
			return false
		}
	}
	return true
}

func allExpectedNodesEligible(expectedNodes []string, eligibleHostnames []string) bool {
	if len(expectedNodes) == 0 {
		return true
	}
	eligible := make(map[string]struct{}, len(eligibleHostnames))
	for _, hostname := range eligibleHostnames {
		name := strings.TrimSpace(hostname)
		if name == "" {
			continue
		}
		eligible[name] = struct{}{}
	}
	for _, hostname := range expectedNodes {
		name := strings.TrimSpace(hostname)
		if name == "" {
			return false
		}
		if _, ok := eligible[name]; !ok {
			return false
		}
	}
	return true
}

func mergeOrdinalNodeMaps(existing map[int]string, current map[int]string, targetReplicas int) map[int]string {
	if targetReplicas < 1 {
		return nil
	}
	out := make(map[int]string, targetReplicas)
	for ordinal := 0; ordinal < targetReplicas; ordinal++ {
		if nodeName := strings.TrimSpace(existing[ordinal]); nodeName != "" {
			out[ordinal] = nodeName
			continue
		}
		if nodeName := strings.TrimSpace(current[ordinal]); nodeName != "" {
			out[ordinal] = nodeName
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func completeOrdinalNodeMapFromStickyHostnames(
	ordinalNodeMap map[int]string,
	stickyNodeHostnames []string,
	targetReplicas int,
) map[int]string {
	if targetReplicas < 1 {
		return nil
	}
	out := make(map[int]string, targetReplicas)
	used := make(map[string]struct{}, targetReplicas)

	for ordinal := 0; ordinal < targetReplicas; ordinal++ {
		nodeName := strings.TrimSpace(ordinalNodeMap[ordinal])
		if nodeName == "" {
			continue
		}
		out[ordinal] = nodeName
		used[nodeName] = struct{}{}
	}

	nextHostname := 0
	for ordinal := 0; ordinal < targetReplicas; ordinal++ {
		if strings.TrimSpace(out[ordinal]) != "" {
			continue
		}
		for nextHostname < len(stickyNodeHostnames) {
			candidate := strings.TrimSpace(stickyNodeHostnames[nextHostname])
			nextHostname++
			if candidate == "" {
				continue
			}
			if _, ok := used[candidate]; ok {
				continue
			}
			out[ordinal] = candidate
			used[candidate] = struct{}{}
			break
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func formatOrdinalNodeMapAnnotation(ordinalNodeMap map[int]string, targetReplicas int) string {
	if len(ordinalNodeMap) == 0 {
		return ""
	}
	if targetReplicas < 1 {
		return ""
	}
	pairs := make([]string, 0, targetReplicas)
	for ordinal := 0; ordinal < targetReplicas; ordinal++ {
		nodeName := strings.TrimSpace(ordinalNodeMap[ordinal])
		if nodeName == "" {
			continue
		}
		pairs = append(pairs, fmt.Sprintf("%d=%s", ordinal, nodeName))
	}
	return strings.Join(pairs, ",")
}

func parseOrdinalNodeMapAnnotation(raw string) (map[int]string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, false
	}
	parts := strings.Split(value, ",")
	out := make(map[int]string, len(parts))
	for _, part := range parts {
		pair := strings.TrimSpace(part)
		if pair == "" {
			continue
		}
		sides := strings.SplitN(pair, "=", 2)
		if len(sides) != 2 {
			return nil, false
		}
		ordinalRaw := strings.TrimSpace(sides[0])
		nodeName := strings.TrimSpace(sides[1])
		ordinal, err := strconv.Atoi(ordinalRaw)
		if err != nil || ordinal < 0 || nodeName == "" {
			return nil, false
		}
		out[ordinal] = nodeName
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func annotationValue(annotations map[string]string, key string) string {
	if len(annotations) == 0 {
		return ""
	}
	return strings.TrimSpace(annotations[key])
}

func setAnnotationValue(annotations map[string]string, key string, value string) map[string]string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if len(annotations) == 0 {
			return nil
		}
		delete(annotations, key)
		if len(annotations) == 0 {
			return nil
		}
		return annotations
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[key] = trimmed
	return annotations
}

func stickyNodeHostnamesFromAffinity(affinity *corev1.Affinity) []string {
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for i := range terms {
		requirements := terms[i].MatchExpressions
		for j := range requirements {
			requirement := requirements[j]
			if requirement.Key != "kubernetes.io/hostname" {
				continue
			}
			if requirement.Operator != corev1.NodeSelectorOpIn {
				continue
			}
			return uniqueSortedStrings(requirement.Values)
		}
	}
	return nil
}

func uniqueSortedStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	uniq := make(map[string]struct{}, len(values))
	for _, value := range values {
		item := strings.TrimSpace(value)
		if item == "" {
			continue
		}
		uniq[item] = struct{}{}
	}
	if len(uniq) == 0 {
		return nil
	}
	out := make([]string, 0, len(uniq))
	for item := range uniq {
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func desiredNodeSelector(tonNode *tonv1alpha1.TonNode) map[string]string {
	if len(tonNode.Spec.NodeSelector) == 0 {
		return nil
	}
	out := make(map[string]string, len(tonNode.Spec.NodeSelector))
	for key, value := range tonNode.Spec.NodeSelector {
		out[key] = value
	}
	return out
}

func (r *TonNodeReconciler) detectStorageClassName(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
) (*string, error) {
	if tonNode.Spec.Storage.StorageClassName != nil {
		name := strings.TrimSpace(*tonNode.Spec.Storage.StorageClassName)
		if name != "" {
			return &name, nil
		}
	}

	var scList storagev1.StorageClassList
	if err := r.List(ctx, &scList); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(scList.Items) == 0 {
		return nil, nil
	}

	defaultClasses := make([]string, 0)
	allClasses := make([]string, 0, len(scList.Items))
	localClasses := make(map[string]struct{})
	hasLonghorn := false
	for i := range scList.Items {
		sc := scList.Items[i]
		allClasses = append(allClasses, sc.Name)
		switch sc.Name {
		case "local-path", "local-storage", "openebs-hostpath", "hostpath":
			localClasses[sc.Name] = struct{}{}
		}
		if sc.Name == "longhorn" {
			hasLonghorn = true
		}
		if sc.Annotations["storageclass.kubernetes.io/is-default-class"] == storageClassDefaultAnnotationValue ||
			sc.Annotations["storageclass.beta.kubernetes.io/is-default-class"] == storageClassDefaultAnnotationValue {
			defaultClasses = append(defaultClasses, sc.Name)
		}
	}

	for _, name := range []string{"local-path", "local-storage", "openebs-hostpath", "hostpath"} {
		if _, ok := localClasses[name]; ok {
			selected := name
			return &selected, nil
		}
	}
	if hasLonghorn {
		selected := "longhorn"
		return &selected, nil
	}
	if len(defaultClasses) > 0 {
		sort.Strings(defaultClasses)
		selected := defaultClasses[0]
		return &selected, nil
	}

	// Some clusters define classes but do not mark one as default.
	// Use a stable fallback to avoid unresolved PVCs in that setup.
	sort.Strings(allClasses)
	selected := allClasses[0]
	return &selected, nil
}

func (r *TonNodeReconciler) updateStatus(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
	readyReplicas int32,
	serviceName string,
	isReady bool,
	reason string,
	message string,
) error {
	originalStatus := tonNode.Status
	tonNode.Status.ObservedGeneration = tonNode.Generation
	tonNode.Status.ReadyReplicas = readyReplicas
	tonNode.Status.ServiceName = serviceName

	conditionStatus := metav1.ConditionFalse
	if isReady {
		conditionStatus = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&tonNode.Status.Conditions, metav1.Condition{
		Type:               readyConditionType,
		Status:             conditionStatus,
		ObservedGeneration: tonNode.Generation,
		Reason:             reason,
		Message:            message,
	})

	if reflect.DeepEqual(originalStatus, tonNode.Status) {
		return nil
	}
	return r.Status().Update(ctx, tonNode)
}

func hostIPPublicEnvVar() corev1.EnvVar {
	return corev1.EnvVar{
		Name: "PUBLIC_IP",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "status.hostIP",
			},
		},
	}
}

func (r *TonNodeReconciler) desiredPublicIPEnv(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
) (corev1.EnvVar, error) {
	if ip := strings.TrimSpace(tonNode.Spec.Network.PublicIP); ip != "" {
		return corev1.EnvVar{Name: "PUBLIC_IP", Value: ip}, nil
	}

	// We can safely resolve a single external IP automatically only for one replica.
	if desiredReplicas(tonNode) == 1 {
		ip, err := r.resolveNodeExternalIP(ctx, tonNode)
		if err != nil {
			return corev1.EnvVar{}, err
		}
		if ip != "" {
			return corev1.EnvVar{Name: "PUBLIC_IP", Value: ip}, nil
		}
	}

	return hostIPPublicEnvVar(), nil
}

func (r *TonNodeReconciler) resolveNodeExternalIP(
	ctx context.Context,
	tonNode *tonv1alpha1.TonNode,
) (string, error) {
	pod := &corev1.Pod{}
	podName := fmt.Sprintf("%s-0", tonNode.Name)
	if err := r.Get(ctx, client.ObjectKey{Name: podName, Namespace: tonNode.Namespace}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}

	nodeName := strings.TrimSpace(pod.Spec.NodeName)
	if nodeName == "" {
		return "", nil
	}

	node := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}

	return nodeAddressByType(node.Status.Addresses, corev1.NodeExternalIP), nil
}

func nodeAddressByType(addresses []corev1.NodeAddress, addressType corev1.NodeAddressType) string {
	for _, address := range addresses {
		if address.Type != addressType {
			continue
		}
		ip := strings.TrimSpace(address.Address)
		if ip != "" {
			return ip
		}
	}
	return ""
}

func hostPortsEnabled(tonNode *tonv1alpha1.TonNode) bool {
	if tonNode.Spec.Network.HostPortsEnabled == nil {
		return true
	}
	return *tonNode.Spec.Network.HostPortsEnabled
}

func holdOnFailureEnabled(tonNode *tonv1alpha1.TonNode) bool {
	if tonNode == nil {
		return false
	}
	return tonNode.Spec.Debug.HoldOnFailure
}

func stickyPlacementEnabled(tonNode *tonv1alpha1.TonNode) bool {
	if tonNode == nil {
		return false
	}
	if !hostPortsEnabled(tonNode) {
		return false
	}
	return strings.TrimSpace(tonNode.Spec.Network.PublicIP) == ""
}

func defaultTonEnv(tonNode *tonv1alpha1.TonNode, publicIP corev1.EnvVar) []corev1.EnvVar {
	return []corev1.EnvVar{
		publicIP,
		{Name: "NETWORK", Value: defaultNetwork},
		{Name: "VALIDATOR_PORT", Value: strconv.Itoa(int(desiredValidatorPort(tonNode)))},
		{Name: "QUIC_PORT", Value: strconv.Itoa(int(desiredQuicPort(tonNode)))},
		{Name: "LITESERVER_PORT", Value: strconv.Itoa(int(desiredLiteServerPort(tonNode)))},
		{Name: "VALIDATOR_CONSOLE_PORT", Value: strconv.Itoa(int(desiredConsolePort(tonNode)))},
		{Name: "TON_ARTIFACTS_DIR", Value: "/ton-artifacts"},
	}
}

func mergeEnvVars(base []corev1.EnvVar, extra []corev1.EnvVar) []corev1.EnvVar {
	if len(extra) == 0 {
		return base
	}
	merged := make([]corev1.EnvVar, 0, len(base)+len(extra))
	positions := make(map[string]int, len(base)+len(extra))
	for _, item := range base {
		positions[item.Name] = len(merged)
		merged = append(merged, item)
	}
	for _, item := range extra {
		if idx, ok := positions[item.Name]; ok {
			merged[idx] = item
			continue
		}
		positions[item.Name] = len(merged)
		merged = append(merged, item)
	}
	return merged
}

func envVarValueByName(envVars []corev1.EnvVar, name string) string {
	for _, item := range envVars {
		if item.Name != name {
			continue
		}
		return strings.TrimSpace(item.Value)
	}
	return ""
}

func desiredExporterPortFromEnv(envVars []corev1.EnvVar) (int32, bool) {
	customParameters := envVarValueByName(envVars, customParametersEnvName)
	if customParameters == "" {
		return 0, false
	}
	exporterAddress := extractExporterAddressFromCustomParameters(customParameters)
	if exporterAddress == "" {
		return 0, false
	}
	return extractExporterPort(exporterAddress)
}

func appendExporterContainerPort(containerPorts []corev1.ContainerPort, exporterPort int32) []corev1.ContainerPort {
	for _, containerPort := range containerPorts {
		if containerPort.Protocol == corev1.ProtocolTCP && containerPort.ContainerPort == exporterPort {
			return containerPorts
		}
	}

	return append(containerPorts, corev1.ContainerPort{
		Name:          exporterContainerPortName,
		ContainerPort: exporterPort,
		Protocol:      corev1.ProtocolTCP,
	})
}

func extractExporterAddressFromCustomParameters(customParameters string) string {
	customParameters = strings.TrimSpace(customParameters)
	if customParameters == "" {
		return ""
	}

	matches := exporterAddressEqualsPattern.FindStringSubmatch(customParameters)
	if len(matches) >= 3 {
		return trimWrappedQuotes(strings.TrimSpace(matches[2]))
	}
	matches = exporterAddressSpacedPattern.FindStringSubmatch(customParameters)
	if len(matches) >= 3 {
		return trimWrappedQuotes(strings.TrimSpace(matches[2]))
	}

	return ""
}

func trimWrappedQuotes(value string) string {
	value = strings.TrimSpace(value)
	if len(value) < 2 {
		return value
	}

	first := value[0]
	last := value[len(value)-1]
	if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
		return strings.TrimSpace(value[1 : len(value)-1])
	}
	return value
}

func extractExporterPort(exporterAddress string) (int32, bool) {
	exporterAddress = strings.TrimSpace(exporterAddress)
	if exporterAddress == "" {
		return 0, false
	}

	lastColon := strings.LastIndex(exporterAddress, ":")
	if lastColon < 0 || lastColon >= len(exporterAddress)-1 {
		return 0, false
	}

	rawPort := strings.TrimSpace(exporterAddress[lastColon+1:])
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	return int32(port), true
}

func labelsForTonNode(tonNode *tonv1alpha1.TonNode) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "ton-node",
		"app.kubernetes.io/component":  "node",
		"app.kubernetes.io/managed-by": "ton-k8s-operator",
		"app.kubernetes.io/instance":   tonNode.Name,
	}
}

func desiredImage(tonNode *tonv1alpha1.TonNode) string {
	return pinnedMyTonCtrlImage(strings.TrimSpace(tonNode.Spec.Image))
}

func pinnedMyTonCtrlImage(image string) string {
	// Older CRDs and Helm releases stored the shipped defaults as tags.
	switch image {
	case "", defaultImageTag:
		return defaultImage
	case chartImageTag:
		return chartImage
	default:
		return image
	}
}

func desiredImagePullPolicy(tonNode *tonv1alpha1.TonNode) corev1.PullPolicy {
	if imagePinnedByDigest(desiredImage(tonNode)) {
		return corev1.PullIfNotPresent
	}
	return corev1.PullAlways
}

func imagePinnedByDigest(image string) bool {
	image = strings.TrimSpace(image)
	if image == "" {
		return false
	}
	return strings.Contains(image, "@")
}

func desiredResources(tonNode *tonv1alpha1.TonNode) corev1.ResourceRequirements {
	desired := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(defaultCPURequest),
			corev1.ResourceMemory: resource.MustParse(defaultMemoryRequest),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(defaultCPULimit),
			corev1.ResourceMemory: resource.MustParse(defaultMemoryLimit),
		},
	}

	for name, quantity := range tonNode.Spec.Resources.Requests {
		desired.Requests[name] = quantity
	}
	for name, quantity := range tonNode.Spec.Resources.Limits {
		desired.Limits[name] = quantity
	}

	if len(tonNode.Spec.Resources.Claims) > 0 {
		desired.Claims = make([]corev1.ResourceClaim, len(tonNode.Spec.Resources.Claims))
		copy(desired.Claims, tonNode.Spec.Resources.Claims)
	}

	return desired
}

func desiredReplicas(tonNode *tonv1alpha1.TonNode) int32 {
	if tonNode.Spec.Replicas == nil || *tonNode.Spec.Replicas < 1 {
		return defaultReplicas
	}
	return *tonNode.Spec.Replicas
}

func desiredStatefulSetReplicas(tonNode *tonv1alpha1.TonNode) int32 {
	_, pauseRequested := pausedReplicasAnnotation(tonNode)
	if pauseRequested {
		return 0
	}
	return desiredReplicas(tonNode)
}

func pausedReplicasAnnotation(tonNode *tonv1alpha1.TonNode) (int32, bool) {
	if tonNode == nil || len(tonNode.Annotations) == 0 {
		return 0, false
	}
	raw := strings.TrimSpace(tonNode.Annotations[kubetonPauseReplicasAnnotationKey])
	if raw == "" {
		return 0, false
	}
	parsed, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || parsed < 0 {
		return 0, false
	}
	return int32(parsed), true
}

func desiredValidatorPort(tonNode *tonv1alpha1.TonNode) int32 {
	if tonNode.Spec.Network.ValidatorPort > 0 {
		return tonNode.Spec.Network.ValidatorPort
	}
	return defaultValidatorPort
}

func desiredLiteServerPort(tonNode *tonv1alpha1.TonNode) int32 {
	if tonNode.Spec.Network.LiteServerPort > 0 {
		return tonNode.Spec.Network.LiteServerPort
	}
	return defaultLiteServerPort
}

func desiredQuicPort(tonNode *tonv1alpha1.TonNode) int32 {
	if tonNode.Spec.Network.QuicPort > 0 {
		return tonNode.Spec.Network.QuicPort
	}
	return defaultQuicPort
}

func desiredConsolePort(tonNode *tonv1alpha1.TonNode) int32 {
	if tonNode.Spec.Network.ValidatorConsolePort > 0 {
		return tonNode.Spec.Network.ValidatorConsolePort
	}
	return defaultConsolePort
}

func parseQuantityOrDefault(raw string, fallback string) resource.Quantity {
	value := strings.TrimSpace(raw)
	if value == "" {
		value = fallback
	}
	qty, err := resource.ParseQuantity(value)
	if err != nil {
		return resource.MustParse(fallback)
	}
	return qty
}
