package controllers

import (
	gocontext "context"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func infraResourcesInOwnerNamespace(
	ctx gocontext.Context,
	managementClient client.Client,
	infraClient client.Client,
	infraClusterSecretRef *corev1.ObjectReference,
	ownerNamespace string,
	resourceNamespace string,
) (bool, error) {
	if resourceNamespace != ownerNamespace {
		return false, nil
	}
	if infraClusterSecretRef == nil {
		return true, nil
	}

	secretNamespace := infraClusterSecretRef.Namespace
	if secretNamespace == "" {
		secretNamespace = ownerNamespace
	}
	secretKey := client.ObjectKey{Namespace: secretNamespace, Name: infraClusterSecretRef.Name}

	managementSecret := &corev1.Secret{}
	if err := managementClient.Get(ctx, secretKey, managementSecret); err != nil {
		return false, errors.Wrap(err, "failed to fetch the management infra kubeconfig secret")
	}

	infraSecret := &corev1.Secret{}
	if err := infraClient.Get(ctx, secretKey, infraSecret); err != nil {
		return false, errors.Wrap(err, "failed to fetch the infra kubeconfig secret")
	}

	return managementSecret.UID != "" && managementSecret.UID == infraSecret.UID, nil
}
