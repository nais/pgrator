// Package iam builds the Google IAM resources (via Config Connector) that let a
// CloudNativePG cluster authenticate to its WAL bucket through GKE Workload
// Identity. No static credentials are involved: barman-cloud is configured with
// googleCredentials.gkeEnvironment, which makes it pick up an OAuth token from
// the metadata server.
package iam

import (
	"fmt"

	iam_cnrm_cloud_google_com_v1beta1 "github.com/nais/pgrator/internal/thirdparty/google/iam/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	WorkloadIdentityRole    = "roles/iam.workloadIdentityUser"
	StorageObjectUserRole   = "roles/storage.objectUser"
	StorageObjectViewerRole = "roles/storage.objectViewer"
	StorageBucketViewerRole = "roles/storage.bucketViewer"
)

func MinimalPolicyMember(name, namespace string) *iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMember {
	return &iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMember{
		TypeMeta: metav1.TypeMeta{
			Kind:       "IAMPolicyMember",
			APIVersion: iam_cnrm_cloud_google_com_v1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
}

// CreateIAMServiceAccount creates the Google service account that the CNPG
// instance pods impersonate through Workload Identity.
func CreateIAMServiceAccount(name, namespace string) *iam_cnrm_cloud_google_com_v1beta1.IAMServiceAccount {
	return &iam_cnrm_cloud_google_com_v1beta1.IAMServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "IAMServiceAccount",
			APIVersion: iam_cnrm_cloud_google_com_v1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: iam_cnrm_cloud_google_com_v1beta1.IAMServiceAccountSpec{
			DisplayName: fmt.Sprintf("Postgres Pod Service Account for team %q", namespace),
		},
	}
}

// CreateWorkloadIdentityPolicyMember binds the Kubernetes service account that
// CloudNativePG creates for the cluster to the Google service account.
func CreateWorkloadIdentityPolicyMember(name, teamNamespace, pgNamespace, clusterGoogleProjectID, gsaName, ksaName string) *iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMember {
	policyMember := MinimalPolicyMember(name, teamNamespace)
	policyMember.Spec = iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMemberSpec{
		Member: fmt.Sprintf("serviceAccount:%s.svc.id.goog[%s/%s]", clusterGoogleProjectID, pgNamespace, ksaName),
		Role:   WorkloadIdentityRole,
		ResourceRef: iam_cnrm_cloud_google_com_v1beta1.ResourceRef{
			APIVersion: new(iam_cnrm_cloud_google_com_v1beta1.GroupVersion.String()),
			Kind:       "IAMServiceAccount",
			Name:       gsaName,
		},
	}
	return policyMember
}

// CreateStorageBucketPolicyMember grants the Google service account access to
// the WAL bucket in the team's Google project.
func CreateStorageBucketPolicyMember(name, namespace, teamGoogleProjectID, gsaName, bucketName, role string) *iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMember {
	member := fmt.Sprintf("serviceAccount:%s@%s.iam.gserviceaccount.com", gsaName, teamGoogleProjectID)
	return CreateStorageBucketMemberPolicy(name, namespace, member, bucketName, role)
}

// CreateStorageBucketMemberPolicy grants an explicit IAM member (for example
// serviceAccount:<email>) the given role on a StorageBucket in namespace.
func CreateStorageBucketMemberPolicy(name, namespace, member, bucketName, role string) *iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMember {
	policyMember := MinimalPolicyMember(name, namespace)
	policyMember.Spec = iam_cnrm_cloud_google_com_v1beta1.IAMPolicyMemberSpec{
		Member: member,
		Role:   role,
		ResourceRef: iam_cnrm_cloud_google_com_v1beta1.ResourceRef{
			APIVersion: new("storage.cnrm.cloud.google.com/v1beta1"),
			Kind:       "StorageBucket",
			Name:       bucketName,
		},
	}
	return policyMember
}
