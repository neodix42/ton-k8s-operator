package controller

import (
	"context"
	"slices"
	"testing"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReconcileValidatorIdentity(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, tonv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	node := &tonv1alpha1.TonNode{
		ObjectMeta: metav1.ObjectMeta{Name: "ton", Namespace: "validators", UID: "ton-uid"},
		Spec: tonv1alpha1.TonNodeSpec{
			Storage: tonv1alpha1.TonNodeStorageSpec{StorageClassName: ptr.To("local-path")},
			Network: tonv1alpha1.TonNodeNetworkSpec{PublicIP: "203.0.113.10"},
		},
	}
	defaultAccount := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: defaultServiceAccountName, Namespace: node.Namespace,
			Annotations: map[string]string{"eks.amazonaws.com/role-arn": "arn:aws:iam::123:role/default"}},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "private-registry"}},
		Secrets:          []corev1.ObjectReference{{Name: "default-token"}},
	}
	r := &TonNodeReconciler{
		Scheme: scheme,
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, defaultAccount).WithStatusSubresource(node).Build(),
	}
	nodeKey := client.ObjectKeyFromObject(node)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: nodeKey}); err != nil {
		t.Fatal(err)
	}
	accountKey := client.ObjectKey{Namespace: node.Namespace, Name: "ton-validator"}
	account := &corev1.ServiceAccount{}
	if err := r.Get(ctx, accountKey, account); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(account, node) || account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Fatalf("wrong managed validator ServiceAccount: %#v", account)
	}
	if len(account.Annotations) != 0 || len(account.Secrets) != 0 || !slices.Equal(account.ImagePullSecrets, defaultAccount.ImagePullSecrets) {
		t.Fatalf("managed validator account inherited identity or lost registry configuration: %#v", account)
	}
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, nodeKey, sts); err != nil {
		t.Fatal(err)
	}
	podSpec := sts.Spec.Template.Spec
	if podSpec.ServiceAccountName != accountKey.Name || podSpec.AutomountServiceAccountToken == nil || *podSpec.AutomountServiceAccountToken {
		t.Fatalf("wrong validator Pod identity: %#v", podSpec)
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(defaultAccount), defaultAccount); err != nil {
		t.Fatal(err)
	}
	defaultAccount.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "replacement-registry"}}
	if err := r.Update(ctx, defaultAccount); err != nil {
		t.Fatal(err)
	}
	requests := r.tonNodesUsingDefaultPullSecrets(ctx, defaultAccount)
	if len(requests) != 1 || requests[0].NamespacedName != nodeKey {
		t.Fatalf("default account update did not enqueue the validator: %#v", requests)
	}
	if _, err := r.Reconcile(ctx, requests[0]); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, accountKey, account); err != nil || !slices.Equal(account.ImagePullSecrets, defaultAccount.ImagePullSecrets) {
		t.Fatalf("validator account registry credentials were not updated: %#v, %v", account, err)
	}

	account.OwnerReferences = nil
	account.AutomountServiceAccountToken = ptr.To(true)
	if err := r.Update(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileValidatorServiceAccount(ctx, node); err == nil {
		t.Fatal("expected an error when the validator account name is already in use")
	}
}

func TestKeyAgentWorkloadIdentity(t *testing.T) {
	const gcpAudience = "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider"
	for _, tc := range []struct{ provider, vendor, audience, credentialEnv string }{
		{provider: "vault"},
		{provider: "kms", vendor: "aws"},
		{provider: "kms", vendor: "aws", audience: "sts.amazonaws.com", credentialEnv: "AWS_WEB_IDENTITY_TOKEN_FILE"},
		{provider: "kms", vendor: kmsVendorGCP, audience: gcpAudience, credentialEnv: "CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE"},
	} {
		t.Run(tc.provider+"/"+tc.vendor+"/"+tc.credentialEnv, func(t *testing.T) {
			node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{KeyManagement: &tonv1alpha1.TonNodeKeyManagementSpec{
				Enabled: true, Provider: tc.provider, KMSVendor: tc.vendor, WorkloadIdentityAudience: tc.audience,
				VaultTransitKey: "transit", KMSKeyID: "kms-key", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "credentials"},
			}}}
			if msg := validateKeyManagementSpec(node); msg != "" {
				t.Fatal(msg)
			}
			pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil)
			projected := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == keyAgentCredentialsVolume })
			if tc.audience == "" {
				if projected != -1 || len(pod.Spec.Containers[1].EnvFrom) != 1 {
					t.Fatal("Secret-based credentials changed")
				}
				return
			}
			if projected < 0 || pod.Spec.Volumes[projected].Projected == nil {
				t.Fatal("missing projected credentials")
			}
			sources := pod.Spec.Volumes[projected].Projected.Sources
			if token := sources[0].ServiceAccountToken; token == nil || token.Audience != tc.audience || ptr.Deref(token.ExpirationSeconds, 0) != 600 {
				t.Fatalf("unexpected token projection: %#v", token)
			}
			if tc.vendor == kmsVendorGCP && (len(sources) != 2 || sources[1].Secret == nil || sources[1].Secret.Name != "credentials") {
				t.Fatalf("missing GCP credential config projection: %#v", sources)
			}
			for _, container := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
				keyAgent := container.Name == keyRestoreContainerName || container.Name == "key-backup"
				credentials := slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool {
					return m.Name == keyAgentCredentialsVolume && m.ReadOnly && m.SubPath == ""
				})
				authState := slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool {
					return m.Name == keyAgentAuthStateVolume
				})
				if credentials != keyAgent || authState != keyAgent || (envVarValueByName(container.Env, tc.credentialEnv) != "") != keyAgent {
					t.Fatalf("unexpected credentials configuration for %s", container.Name)
				}
				if keyAgent && len(container.EnvFrom) != 0 {
					t.Fatalf("projected identity container %s imports the whole credentials Secret", container.Name)
				}
			}
			node.Spec.KeyManagement.WorkloadIdentityAudience = "https://kubernetes.default.svc"
			if msg := validateKeyManagementSpec(node); msg == "" {
				t.Fatal("accepted a Kubernetes API audience as a cloud provider audience")
			}
		})
	}
}
