package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	dmzEndpointLabel   = "ton-k8s-operator.neodix42.io/dmz-endpoint"
	dmzServicePoolKey  = "svccontroller.k3s.cattle.io/lbpool"
	dmzServicePoolName = "kubeton-dmz"
)

func (r *TonNodeReconciler) reconcileDMZServices(ctx context.Context, tonNode *tonv1alpha1.TonNode) error {
	desiredNames := make(map[string]struct{})
	if dmzRoutingEnabled(tonNode) {
		if err := r.checkDMZPortClaims(ctx, tonNode); err != nil {
			return err
		}
		// Keep edge ports reserved while kubeton temporarily pauses the StatefulSet.
		for ordinal := int32(0); ordinal < desiredReplicas(tonNode); ordinal++ {
			serviceName := dmzServiceName(tonNode.Name, ordinal)
			if err := r.reconcileDMZService(ctx, tonNode, serviceName, ordinal); err != nil {
				return err
			}
			desiredNames[serviceName] = struct{}{}
		}
	}

	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(tonNode.Namespace), client.MatchingLabels{dmzEndpointLabel: "true"}); err != nil {
		return err
	}
	for i := range services.Items {
		service := &services.Items[i]
		if _, desired := desiredNames[service.Name]; desired || !metav1.IsControlledBy(service, tonNode) {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, service, client.Preconditions{UID: &service.UID})); err != nil {
			return err
		}
	}
	return nil
}

func (r *TonNodeReconciler) checkDMZPortClaims(ctx context.Context, tonNode *tonv1alpha1.TonNode) error {
	// A subsequent TonNode reconcile must see Services created by the preceding
	// reconcile, even if the informer cache has not observed those writes yet.
	reader := r.apiReader
	if reader == nil {
		reader = r.Client
	}
	var services corev1.ServiceList
	if err := reader.List(ctx, &services, client.MatchingLabels{dmzServicePoolKey: dmzServicePoolName}); err != nil {
		return err
	}
	adnlFirst := desiredValidatorPort(tonNode)
	quicFirst := desiredQuicPort(tonNode)
	replicas := desiredReplicas(tonNode)
	for _, service := range services.Items {
		if service.Spec.Type != corev1.ServiceTypeLoadBalancer || service.Spec.LoadBalancerClass != nil || metav1.IsControlledBy(&service, tonNode) {
			continue
		}
		for _, port := range service.Spec.Ports {
			if port.Protocol != corev1.ProtocolUDP {
				continue
			}
			if (port.Port >= adnlFirst && port.Port-adnlFirst < replicas) || (port.Port >= quicFirst && port.Port-quicFirst < replicas) {
				return fmt.Errorf("UDP port %d in K3s ServiceLB pool %s is already used by Service %s/%s",
					port.Port, dmzServicePoolName, service.Namespace, service.Name)
			}
		}
	}
	return nil
}

func (r *TonNodeReconciler) reconcileDMZService(ctx context.Context, tonNode *tonv1alpha1.TonNode, name string, ordinal int32) error {
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tonNode.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		if service.ResourceVersion != "" && !metav1.IsControlledBy(service, tonNode) {
			return fmt.Errorf("Service %s/%s already exists and is not owned by this TonNode", service.Namespace, service.Name)
		}
		service.Spec.Selector = labelsForTonNode(tonNode)
		service.Spec.Selector[appsv1.StatefulSetPodNameLabel] = fmt.Sprintf("%s-%d", tonNode.Name, ordinal)
		service.Labels = labelsForTonNode(tonNode)
		service.Labels[dmzEndpointLabel] = "true"
		service.Labels[dmzServicePoolKey] = dmzServicePoolName
		service.Spec.Type = corev1.ServiceTypeLoadBalancer
		service.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
		service.Spec.AllocateLoadBalancerNodePorts = ptr.To(false)
		adnlPort := desiredValidatorPort(tonNode) + ordinal
		quicPort := desiredQuicPort(tonNode) + ordinal
		service.Spec.Ports = []corev1.ServicePort{
			{Name: "validator-udp", Port: adnlPort, TargetPort: intstr.FromInt32(adnlPort), Protocol: corev1.ProtocolUDP},
			{Name: "quic-udp", Port: quicPort, TargetPort: intstr.FromInt32(quicPort), Protocol: corev1.ProtocolUDP},
		}
		return controllerutil.SetControllerReference(tonNode, service, r.Scheme)
	})
	return err
}

func dmzServiceName(tonNodeName string, ordinal int32) string {
	name := fmt.Sprintf("%s-dmz-%d", tonNodeName, ordinal)
	if len(name) <= 63 {
		return name
	}
	hash := sha256.Sum256([]byte(name))
	return fmt.Sprintf("%s-%x", strings.TrimRight(name[:54], "-"), hash[:4])
}
