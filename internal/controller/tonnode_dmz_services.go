package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	dmzEndpointLabel         = "ton-k8s-operator.neodix42.io/dmz-endpoint"
	dmzGatewayLabel          = "ton-k8s-operator.neodix42.io/dmz-gateway"
	dmzGatewayEndpointLabel  = "ton-k8s-operator.neodix42.io/dmz-gateway-endpoint"
	dmzLabelValue            = "true"
	dmzGatewayNodeAnnotation = "ton-k8s-operator.neodix42.io/dmz-gateway-node"
	dmzServiceUIDAnnotation  = "ton-k8s-operator.neodix42.io/dmz-service-uid"
	dmzServicePoolKey        = "svccontroller.k3s.cattle.io/lbpool"
	dmzServicePoolName       = "kubeton-dmz"
)

func (r *TonNodeReconciler) reconcileDMZServices(ctx context.Context, tonNode *tonv1alpha1.TonNode) error {
	desiredNames := make(map[string]struct{})
	desiredGateways := make(map[string]struct{})
	if dmzRoutingEnabled(tonNode) {
		gateway, managedGateway := tonNode.Annotations[dmzGatewayNodeAnnotation]
		if managedGateway {
			if strings.TrimSpace(gateway) == "" {
				return fmt.Errorf("%s must name a Kubernetes node", dmzGatewayNodeAnnotation)
			}
			if strings.TrimSpace(r.DMZGatewayImage) == "" {
				return fmt.Errorf("DMZ forwarding requires the operator image in KUBETON_GATEWAY_IMAGE")
			}
			node := &corev1.Node{}
			if err := r.Get(ctx, client.ObjectKey{Name: gateway}, node); err != nil {
				return fmt.Errorf("get DMZ gateway node %q: %w", gateway, err)
			}
		}
		if err := r.checkDMZPortClaims(ctx, tonNode, gateway); err != nil {
			return err
		}
		// Keep edge ports reserved while kubeton temporarily pauses the StatefulSet.
		for ordinal := int32(0); ordinal < desiredReplicas(tonNode); ordinal++ {
			serviceName := dmzServiceName(tonNode.Name, ordinal)
			service, err := r.reconcileDMZService(ctx, tonNode, serviceName, ordinal, managedGateway)
			if err != nil {
				return err
			}
			desiredNames[serviceName] = struct{}{}
			if managedGateway {
				if err := r.reconcileDMZGateway(ctx, tonNode, service, gateway); err != nil {
					return err
				}
				desiredGateways[serviceName] = struct{}{}
			}
		}
	}

	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(tonNode.Namespace), client.MatchingLabels{dmzEndpointLabel: dmzLabelValue}); err != nil {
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

	var deployments appsv1.DeploymentList
	if err := r.List(ctx, &deployments, client.InNamespace(tonNode.Namespace), client.MatchingLabels{dmzGatewayLabel: dmzLabelValue}); err != nil {
		return err
	}
	for i := range deployments.Items {
		deployment := &deployments.Items[i]
		if _, desired := desiredGateways[deployment.Name]; desired || !metav1.IsControlledBy(deployment, tonNode) {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, deployment, client.Preconditions{UID: &deployment.UID})); err != nil {
			return err
		}
	}
	return nil
}

func (r *TonNodeReconciler) checkDMZPortClaims(ctx context.Context, tonNode *tonv1alpha1.TonNode, gateway string) error {
	// A subsequent TonNode reconcile must see resources created by the preceding
	// reconcile, even if the informer cache has not observed those writes yet.
	reader := r.apiReader
	if reader == nil {
		reader = r.Client
	}
	adnlFirst := desiredValidatorPort(tonNode)
	quicFirst := desiredQuicPort(tonNode)
	replicas := desiredReplicas(tonNode)
	claimsPort := func(port int32) bool {
		return (port >= adnlFirst && port-adnlFirst < replicas) || (port >= quicFirst && port-quicFirst < replicas)
	}
	if gateway != "" {
		var deployments appsv1.DeploymentList
		if err := reader.List(ctx, &deployments, client.MatchingLabels{dmzGatewayLabel: dmzLabelValue}); err != nil {
			return err
		}
		for _, deployment := range deployments.Items {
			if deployment.Annotations[dmzGatewayNodeAnnotation] != gateway || metav1.IsControlledBy(&deployment, tonNode) {
				continue
			}
			for _, container := range deployment.Spec.Template.Spec.Containers {
				for _, port := range container.Ports {
					if port.Protocol == corev1.ProtocolUDP && claimsPort(port.HostPort) {
						return fmt.Errorf("UDP port %d on DMZ gateway node %s is already used by Deployment %s/%s",
							port.HostPort, gateway, deployment.Namespace, deployment.Name)
					}
				}
			}
		}
		return nil
	}

	var services corev1.ServiceList
	if err := reader.List(ctx, &services, client.MatchingLabels{dmzServicePoolKey: dmzServicePoolName}); err != nil {
		return err
	}
	for _, service := range services.Items {
		if service.Spec.Type != corev1.ServiceTypeLoadBalancer || service.Spec.LoadBalancerClass != nil || metav1.IsControlledBy(&service, tonNode) {
			continue
		}
		for _, port := range service.Spec.Ports {
			if port.Protocol == corev1.ProtocolUDP && claimsPort(port.Port) {
				return fmt.Errorf("UDP port %d in K3s ServiceLB pool %s is already used by Service %s/%s",
					port.Port, dmzServicePoolName, service.Namespace, service.Name)
			}
		}
	}
	return nil
}

func (r *TonNodeReconciler) reconcileDMZService(ctx context.Context, tonNode *tonv1alpha1.TonNode, name string, ordinal int32, managedGateway bool) (*corev1.Service, error) {
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tonNode.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		if service.ResourceVersion != "" && !metav1.IsControlledBy(service, tonNode) {
			return fmt.Errorf("Service %s/%s already exists and is not owned by this TonNode", service.Namespace, service.Name)
		}
		service.Spec.Selector = labelsForTonNode(tonNode)
		service.Spec.Selector[appsv1.StatefulSetPodNameLabel] = fmt.Sprintf("%s-%d", tonNode.Name, ordinal)
		service.Labels = labelsForTonNode(tonNode)
		service.Labels[dmzEndpointLabel] = dmzLabelValue
		if managedGateway {
			service.Spec.Type = corev1.ServiceTypeClusterIP
			service.Spec.ExternalTrafficPolicy = ""
			service.Spec.AllocateLoadBalancerNodePorts = nil
			service.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicySingleStack)
			service.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		} else {
			// Preserve existing deployments that opted into the K3s ServiceLB mode.
			service.Labels[dmzServicePoolKey] = dmzServicePoolName
			service.Spec.Type = corev1.ServiceTypeLoadBalancer
			service.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
			service.Spec.AllocateLoadBalancerNodePorts = ptr.To(false)
		}
		adnlPort := desiredValidatorPort(tonNode) + ordinal
		quicPort := desiredQuicPort(tonNode) + ordinal
		service.Spec.Ports = []corev1.ServicePort{
			{Name: "validator-udp", Port: adnlPort, TargetPort: intstr.FromInt32(adnlPort), Protocol: corev1.ProtocolUDP},
			{Name: "quic-udp", Port: quicPort, TargetPort: intstr.FromInt32(quicPort), Protocol: corev1.ProtocolUDP},
		}
		return controllerutil.SetControllerReference(tonNode, service, r.Scheme)
	})
	return service, err
}

func (r *TonNodeReconciler) reconcileDMZGateway(ctx context.Context, tonNode *tonv1alpha1.TonNode, service *corev1.Service, gateway string) error {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: service.Name, Namespace: service.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, deployment, func() error {
		if deployment.ResourceVersion != "" && !metav1.IsControlledBy(deployment, tonNode) {
			return fmt.Errorf("Deployment %s/%s already exists and is not owned by this TonNode", deployment.Namespace, deployment.Name)
		}
		labels := labelsForTonNode(tonNode)
		labels["app.kubernetes.io/name"] = "ton-dmz-gateway"
		labels[dmzGatewayLabel] = dmzLabelValue
		labels[dmzGatewayEndpointLabel] = service.Name
		deployment.Labels = labels
		if deployment.Annotations == nil {
			deployment.Annotations = make(map[string]string)
		}
		deployment.Annotations[dmzGatewayNodeAnnotation] = gateway
		deployment.Spec.Replicas = ptr.To(int32(1))
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		deployment.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		template := &deployment.Spec.Template
		template.Labels = labels
		// The relay resolves the Service at startup. Roll it when a deleted
		// Service is recreated and can have a different ClusterIP.
		if template.Annotations == nil {
			template.Annotations = make(map[string]string)
		}
		template.Annotations[dmzServiceUIDAnnotation] = string(service.UID)
		pod := &template.Spec
		pod.AutomountServiceAccountToken = ptr.To(false)
		pod.NodeSelector = map[string]string{corev1.LabelOSStable: "linux"}
		pod.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
					{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{gateway}},
				}}},
			},
		}}
		pod.Tolerations = []corev1.Toleration{
			{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			{Key: "node-role.kubernetes.io/master", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		}
		pod.SecurityContext = &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
		container := corev1.Container{
			Name:                     "gateway",
			Image:                    strings.TrimSpace(r.DMZGatewayImage),
			ImagePullPolicy:          corev1.PullIfNotPresent,
			TerminationMessagePath:   corev1.TerminationMessagePathDefault,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			Command:                  []string{"/manager"},
			Args:                     []string{"dmz-udp-forward", "--health-listen", ":8081"},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
					Path: "/readyz", Port: intstr.FromInt32(8081), Scheme: corev1.URISchemeHTTP,
				}},
				PeriodSeconds:    5,
				TimeoutSeconds:   1,
				SuccessThreshold: 1,
				FailureThreshold: 3,
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
			},
			SecurityContext: &corev1.SecurityContext{
				RunAsNonRoot:             ptr.To(true),
				RunAsUser:                ptr.To(int64(65532)),
				RunAsGroup:               ptr.To(int64(65532)),
				AllowPrivilegeEscalation: ptr.To(false),
				ReadOnlyRootFilesystem:   ptr.To(true),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
		}
		for _, port := range service.Spec.Ports {
			container.Args = append(container.Args, "--forward", fmt.Sprintf("%d=%s:%d", port.Port, service.Name, port.Port))
			container.Ports = append(container.Ports, corev1.ContainerPort{Name: port.Name, Protocol: corev1.ProtocolUDP, HostPort: port.Port, ContainerPort: port.Port})
			if port.Port < 1024 {
				pod.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: "0"}}
			}
		}
		pod.Containers = []corev1.Container{container}
		return controllerutil.SetControllerReference(tonNode, deployment, r.Scheme)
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
