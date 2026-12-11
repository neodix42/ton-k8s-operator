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
	"fmt"
	"regexp"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	defaultServiceAccountName   = "default"
	kmsVendorGCP                = "gcp"
	awsWorkloadIdentityAudience = "sts.amazonaws.com"
	keyAgentCredentialsVolume   = "key-agent-credentials"
	keyAgentCredentialsPath     = "/var/run/secrets/ton-key-agent"
	keyAgentTokenFile           = "token"
	gcpCredentialConfigFile     = "gcp-credential-config.json"
	keyAgentAuthStateVolume     = "key-agent-auth-state"
	keyAgentAuthStatePath       = "/var/ton-key-agent"
)

var gcpWorkloadIdentityAudience = regexp.MustCompile(`^https://iam\.googleapis\.com/projects/[0-9]+/locations/global/workloadIdentityPools/[a-z0-9-]+/providers/[a-z0-9-]+$`)

func validatorServiceAccountName(tonNode *tonv1alpha1.TonNode) string {
	return tonNode.Name + "-validator"
}

func (r *TonNodeReconciler) reconcileValidatorServiceAccount(ctx context.Context, tonNode *tonv1alpha1.TonNode) error {
	var defaultAccount corev1.ServiceAccount
	if err := r.Get(ctx, client.ObjectKey{Namespace: tonNode.Namespace, Name: defaultServiceAccountName}, &defaultAccount); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("read default image pull secrets: %w", err)
	}

	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: validatorServiceAccountName(tonNode), Namespace: tonNode.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, account, func() error {
		if account.ResourceVersion != "" && !metav1.IsControlledBy(account, tonNode) {
			return fmt.Errorf("validator ServiceAccount %s/%s already exists with a different owner", account.Namespace, account.Name)
		}
		if !account.DeletionTimestamp.IsZero() {
			return fmt.Errorf("validator ServiceAccount %s/%s is being deleted", account.Namespace, account.Name)
		}
		account.Labels = labelsForTonNode(tonNode)
		account.AutomountServiceAccountToken = ptr.To(false)
		// Retain registry access on upgrade. Kubelet uses these references to
		// pull images without exposing their credentials to containers.
		account.ImagePullSecrets = defaultAccount.ImagePullSecrets
		return controllerutil.SetControllerReference(tonNode, account, r.Scheme)
	})
	return err
}

func (r *TonNodeReconciler) tonNodesUsingDefaultPullSecrets(ctx context.Context, account client.Object) []ctrl.Request {
	var nodes tonv1alpha1.TonNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(account.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "list TonNodes for default ServiceAccount image pull secrets")
		return nil
	}
	requests := make([]ctrl.Request, 0, len(nodes.Items))
	for i := range nodes.Items {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&nodes.Items[i])})
	}
	return requests
}

func configureKeyAgentWorkloadIdentity(tonNode *tonv1alpha1.TonNode, podSpec *corev1.PodSpec, agents ...*corev1.Container) {
	audience := tonNode.Spec.KeyManagement.WorkloadIdentityAudience
	if audience == "" {
		return
	}
	secretName := desiredKeyAgentSecretName(tonNode)
	secretEnv := func(name, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secretName}, Key: key,
		}}}
	}
	credentials := &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To[int32](0o444),
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: audience, ExpirationSeconds: ptr.To[int64](600), Path: keyAgentTokenFile,
		}}},
	}
	// Keep SDK configuration and cached credentials on a private memory mount.
	// The validator and key agents already share /tmp for checkpoint requests.
	env := []corev1.EnvVar{{Name: "HOME", Value: keyAgentAuthStatePath}}
	switch desiredKMSVendor(tonNode) {
	case "aws":
		env = append(env,
			secretEnv("AWS_ROLE_ARN", "AWS_ROLE_ARN"),
			secretEnv("AWS_REGION", "AWS_REGION"),
			secretEnv("AWS_DEFAULT_REGION", "AWS_REGION"),
			corev1.EnvVar{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: keyAgentCredentialsPath + "/" + keyAgentTokenFile},
			corev1.EnvVar{Name: "AWS_EC2_METADATA_DISABLED", Value: "true"},
			corev1.EnvVar{Name: "AWS_CONFIG_FILE", Value: "/dev/null"},
			corev1.EnvVar{Name: "AWS_SHARED_CREDENTIALS_FILE", Value: "/dev/null"},
			corev1.EnvVar{Name: "AWS_ACCESS_KEY_ID"},
			corev1.EnvVar{Name: "AWS_SECRET_ACCESS_KEY"},
			corev1.EnvVar{Name: "AWS_SESSION_TOKEN"},
			corev1.EnvVar{Name: "AWS_CONTAINER_CREDENTIALS_FULL_URI"},
			corev1.EnvVar{Name: "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"},
		)
	case kmsVendorGCP:
		credentials.Sources = append(credentials.Sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
			Items:                []corev1.KeyToPath{{Key: gcpCredentialConfigFile, Path: gcpCredentialConfigFile}},
		}})
		configPath := keyAgentCredentialsPath + "/" + gcpCredentialConfigFile
		env = append(env,
			secretEnv("KMS_PROJECT_ID", "KMS_PROJECT_ID"),
			secretEnv("KMS_LOCATION", "KMS_LOCATION"),
			secretEnv("KMS_KEY_RING", "KMS_KEY_RING"),
			corev1.EnvVar{Name: "CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE", Value: configPath},
			corev1.EnvVar{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: configPath},
			corev1.EnvVar{Name: "CLOUDSDK_CONFIG", Value: keyAgentAuthStatePath + "/gcloud"},
		)
	default:
		return
	}
	podSpec.Volumes = append(podSpec.Volumes,
		corev1.Volume{Name: keyAgentCredentialsVolume, VolumeSource: corev1.VolumeSource{Projected: credentials}},
		corev1.Volume{Name: keyAgentAuthStateVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory, SizeLimit: ptr.To(resource.MustParse("64Mi")),
		}}},
	)
	for _, agent := range agents {
		agent.EnvFrom = nil
		agent.Env = mergeEnvVars(agent.Env, env)
		agent.VolumeMounts = append(agent.VolumeMounts,
			corev1.VolumeMount{Name: keyAgentCredentialsVolume, MountPath: keyAgentCredentialsPath, ReadOnly: true},
			corev1.VolumeMount{Name: keyAgentAuthStateVolume, MountPath: keyAgentAuthStatePath},
		)
	}
}
