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

func TestReconcileDMZServices(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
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
	foreignService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "different-dmz-0", Namespace: node.Namespace, Labels: map[string]string{dmzEndpointLabel: "true"},
	}}
	r := &TonNodeReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreignService).Build(), Scheme: scheme}
	reconcile := func() {
		t.Helper()
		if err := r.reconcileDMZServices(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	getService := func(name string) (*corev1.Service, error) {
		service := &corev1.Service{}
		return service, r.Get(ctx, client.ObjectKey{Namespace: node.Namespace, Name: name}, service)
	}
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
	if _, err := getService("tonnode-dmz-0"); !apierrors.IsNotFound(err) {
		t.Fatalf("partially allocated DMZ endpoint despite port conflict: %v", err)
	}
	conflict.Spec.Ports[0].Protocol = corev1.ProtocolTCP
	if err := r.Update(ctx, conflict); err != nil {
		t.Fatal(err)
	}
	reconcile()
	service, err := getService("tonnode-dmz-1")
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

	node.Annotations[kubetonPauseReplicasAnnotationKey] = "2"
	reconcile()
	if _, err := getService(service.Name); err != nil {
		t.Fatalf("pause removed a stable DMZ endpoint: %v", err)
	}
	node.Spec.Replicas = ptr.To(int32(1))
	reconcile()
	if _, err := getService(service.Name); !apierrors.IsNotFound(err) {
		t.Fatalf("scale-down retained an obsolete DMZ endpoint: %v", err)
	}
	delete(node.Annotations, dmzPortsAnnotation)
	delete(node.Annotations, dmzPublicIPAnnotation)
	reconcile()
	if _, err := getService("tonnode-dmz-0"); !apierrors.IsNotFound(err) {
		t.Fatalf("disabling DMZ retained a DMZ endpoint: %v", err)
	}
	if _, err := getService(foreignService.Name); err != nil {
		t.Fatalf("reconcile removed a Service it does not own: %v", err)
	}
}
