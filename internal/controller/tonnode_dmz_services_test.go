package controller

import (
	"context"
	"strings"
	"testing"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testDMZGatewayName = "edge"
	testDMZEndpoint0   = "tonnode-dmz-0"
	testDMZEndpoint1   = "tonnode-dmz-1"
)

func TestReconcileDMZServicesLegacyEndpoint(t *testing.T) {
	ctx := context.Background()
	r, node := newDMZServicesTest(t)
	conflict := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "competing-lb", Namespace: "different", Labels: map[string]string{dmzServicePoolKey: dmzServicePoolName},
		},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Port: defaultQuicPort + 1, Protocol: corev1.ProtocolUDP}},
		},
	}
	if err := r.Create(ctx, conflict); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileDMZServices(ctx, node); err == nil || !strings.Contains(err.Error(), "different/competing-lb") {
		t.Fatalf("expected a port conflict across namespaces, got %v", err)
	}
	if _, err := getDMZTestService(r, node.Namespace, testDMZEndpoint0); !apierrors.IsNotFound(err) {
		t.Fatalf("partially allocated DMZ endpoint despite port conflict: %v", err)
	}
	conflict.Spec.Ports[0].Protocol = corev1.ProtocolTCP
	if err := r.Update(ctx, conflict); err != nil {
		t.Fatal(err)
	}
	requireDMZServiceReconcile(t, r, node)
	service, err := getDMZTestService(r, node.Namespace, testDMZEndpoint1)
	if err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(service, node) || service.Labels[dmzServicePoolKey] != dmzServicePoolName ||
		service.Spec.Selector[appsv1.StatefulSetPodNameLabel] != "tonnode-1" {
		t.Fatalf("unexpected DMZ Service ownership or selection: %+v", service)
	}
	if service.Spec.Type != corev1.ServiceTypeLoadBalancer || service.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyCluster ||
		ptr.Deref(service.Spec.AllocateLoadBalancerNodePorts, true) {
		t.Fatalf("unexpected DMZ Service exposure: %+v", service.Spec)
	}
	ports := service.Spec.Ports
	if len(ports) != 2 || ports[0].Port != defaultValidatorPort+1 || ports[1].Port != defaultQuicPort+1 {
		t.Fatalf("unexpected DMZ Service ports: %+v", ports)
	}
	for _, port := range ports {
		if port.Protocol != corev1.ProtocolUDP || port.Port != port.TargetPort.IntVal || port.NodePort != 0 {
			t.Fatalf("unexpected DMZ Service port: %+v", port)
		}
	}
}

func TestReconcileDMZServicesManagedGateway(t *testing.T) {
	ctx := context.Background()
	r, node := newDMZServicesTest(t)
	// Start with the legacy public Service so the managed gateway must migrate it.
	requireDMZServiceReconcile(t, r, node)
	node.Annotations[dmzGatewayNodeAnnotation] = testDMZGatewayName
	otherGateway := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-gateway", Namespace: "different",
			Labels:      map[string]string{dmzGatewayLabel: dmzLabelValue},
			Annotations: map[string]string{dmzGatewayNodeAnnotation: testDMZGatewayName},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Ports: []corev1.ContainerPort{{HostPort: defaultQuicPort + 1, Protocol: corev1.ProtocolUDP}},
		}}}}},
	}
	if err := r.Create(ctx, otherGateway); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileDMZServices(ctx, node); err == nil || !strings.Contains(err.Error(), "different/other-gateway") {
		t.Fatalf("expected a port conflict on the selected gateway, got %v", err)
	}
	otherGateway.Annotations[dmzGatewayNodeAnnotation] = "different-edge"
	if err := r.Update(ctx, otherGateway); err != nil {
		t.Fatal(err)
	}
	requireDMZServiceReconcile(t, r, node)
	service, err := getDMZTestService(r, node.Namespace, testDMZEndpoint1)
	if err != nil {
		t.Fatal(err)
	}
	if service.Spec.Type != corev1.ServiceTypeClusterIP || service.Labels[dmzServicePoolKey] != "" ||
		service.Spec.AllocateLoadBalancerNodePorts != nil || service.Spec.ExternalTrafficPolicy != "" {
		t.Fatalf("managed gateway left an external Service: %+v", service.Spec)
	}
	deployment := &appsv1.Deployment{}
	deploymentKey := client.ObjectKey{Namespace: node.Namespace, Name: service.Name}
	if err := r.Get(ctx, deploymentKey, deployment); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(deployment, node) || deployment.Annotations[dmzGatewayNodeAnnotation] != testDMZGatewayName ||
		deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType || deployment.Labels[dmzGatewayLabel] != dmzLabelValue ||
		deployment.Spec.Template.Labels["app.kubernetes.io/name"] != "ton-dmz-gateway" {
		t.Fatalf("unexpected gateway deployment: %+v", deployment)
	}
	pod := deployment.Spec.Template.Spec
	nodeFields := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields
	if pod.NodeName != "" || len(nodeFields) != 1 || nodeFields[0].Key != "metadata.name" || nodeFields[0].Values[0] != testDMZGatewayName ||
		ptr.Deref(pod.AutomountServiceAccountToken, true) {
		t.Fatalf("unexpected gateway node placement or credentials: %+v", pod)
	}
	container := pod.Containers[0]
	if container.Image != r.DMZGatewayImage || strings.Join(container.Args, " ") != "dmz-udp-forward --health-listen :8081 --forward 30002=tonnode-dmz-1:30002 --forward 31002=tonnode-dmz-1:31002" ||
		!ptr.Deref(container.SecurityContext.RunAsNonRoot, false) || container.ReadinessProbe.HTTPGet.Path != "/readyz" {
		t.Fatalf("unexpected relay invocation or sandbox: %+v", container)
	}
	for _, port := range container.Ports {
		if port.Protocol != corev1.ProtocolUDP || port.HostPort != port.ContainerPort {
			t.Fatalf("unexpected relay port: %+v", port)
		}
	}
}

func TestReconcileDMZServicesLifecycle(t *testing.T) {
	ctx := context.Background()
	r, node := newDMZServicesTest(t)
	foreignService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "different-dmz-0", Namespace: node.Namespace, Labels: map[string]string{dmzEndpointLabel: dmzLabelValue},
	}}
	if err := r.Create(ctx, foreignService); err != nil {
		t.Fatal(err)
	}
	node.Annotations[dmzGatewayNodeAnnotation] = testDMZGatewayName
	requireDMZServiceReconcile(t, r, node)
	node.Annotations[kubetonPauseReplicasAnnotationKey] = "2"
	requireDMZServiceReconcile(t, r, node)
	if _, err := getDMZTestService(r, node.Namespace, testDMZEndpoint1); err != nil {
		t.Fatalf("pause removed a stable DMZ endpoint: %v", err)
	}
	deployment := &appsv1.Deployment{}
	deploymentKey := client.ObjectKey{Namespace: node.Namespace, Name: testDMZEndpoint1}
	if err := r.Get(ctx, deploymentKey, deployment); err != nil {
		t.Fatalf("pause removed a stable DMZ gateway: %v", err)
	}

	node.Spec.Replicas = ptr.To(int32(1))
	requireDMZServiceReconcile(t, r, node)
	if _, err := getDMZTestService(r, node.Namespace, testDMZEndpoint1); !apierrors.IsNotFound(err) {
		t.Fatalf("scale-down retained an obsolete DMZ endpoint: %v", err)
	}
	if err := r.Get(ctx, deploymentKey, deployment); !apierrors.IsNotFound(err) {
		t.Fatalf("scale-down retained an obsolete DMZ gateway: %v", err)
	}

	delete(node.Annotations, dmzPortsAnnotation)
	delete(node.Annotations, dmzPublicIPAnnotation)
	delete(node.Annotations, dmzGatewayNodeAnnotation)
	requireDMZServiceReconcile(t, r, node)
	if _, err := getDMZTestService(r, node.Namespace, testDMZEndpoint0); !apierrors.IsNotFound(err) {
		t.Fatalf("disabling DMZ retained a DMZ endpoint: %v", err)
	}
	deploymentKey.Name = testDMZEndpoint0
	if err := r.Get(ctx, deploymentKey, deployment); !apierrors.IsNotFound(err) {
		t.Fatalf("disabling DMZ retained a DMZ gateway: %v", err)
	}
	if _, err := getDMZTestService(r, node.Namespace, foreignService.Name); err != nil {
		t.Fatalf("reconcile removed a Service it does not own: %v", err)
	}
}

func newDMZServicesTest(t *testing.T) (*TonNodeReconciler, *tonv1alpha1.TonNode) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := tonv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := &tonv1alpha1.TonNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tonnode",
			Namespace: "ton",
			UID:       "tonnode-uid",
			Annotations: map[string]string{
				dmzPublicIPAnnotation: "198.51.100.7",
				dmzPortsAnnotation:    "contiguous",
			},
		},
	}
	node.Spec.Replicas = ptr.To(int32(2))
	gatewayNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testDMZGatewayName}}
	return &TonNodeReconciler{
		Client:          fake.NewClientBuilder().WithScheme(scheme).WithObjects(gatewayNode).Build(),
		Scheme:          scheme,
		DMZGatewayImage: "localhost/operator:test",
	}, node
}

func requireDMZServiceReconcile(t *testing.T, r *TonNodeReconciler, node *tonv1alpha1.TonNode) {
	t.Helper()
	if err := r.reconcileDMZServices(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

func getDMZTestService(r *TonNodeReconciler, namespace, name string) (*corev1.Service, error) {
	service := &corev1.Service{}
	err := r.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, service)
	return service, err
}
