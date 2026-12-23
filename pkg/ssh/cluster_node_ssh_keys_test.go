package ssh_test

import (
	gocontext "context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/context"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/ssh"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/testing"
)

var (
	clusterName         = "test-cluster"
	kubevirtClusterName = "test-kubevirt-cluster"
	kubevirtCluster     = testing.NewKubevirtCluster(clusterName, kubevirtClusterName)
	cluster             = testing.NewCluster(clusterName, kubevirtCluster)

	clusterContext = &context.ClusterContext{
		Logger:          ctrl.LoggerFrom(gocontext.TODO()).WithName("test"),
		Context:         gocontext.TODO(),
		Cluster:         cluster,
		KubevirtCluster: kubevirtCluster,
	}
	clusterNodeSshKeys ssh.ClusterNodeSshKeys
)
var _ = Describe("ClusterNodeSshKeys", func() {
	var (
		fakeClient client.Client
	)
	Context("when ssh keys have not been set to context yet", func() {
		BeforeEach(func() {
			objects := []client.Object{
				cluster,
				kubevirtCluster,
			}
			fakeClient = fake.NewClientBuilder().WithScheme(testing.SetupScheme()).WithObjects(objects...).Build()
			clusterNodeSshKeys = ssh.ClusterNodeSshKeys{
				Client:         fakeClient,
				ClusterContext: clusterContext,
			}
		})
		It("generate keys should successfully generate new keys", func() {
			Expect(clusterNodeSshKeys.GenerateNewKeys()).To(Succeed())
		})
		It("persist keys fails to persist nil value to secret", func() {
			resp, errors := clusterNodeSshKeys.PersistKeysToSecret()
			Expect(resp).To(BeNil())
			Expect(errors).To(HaveOccurred())
		})
		It("get keys does not return a value and there is no error", func() {
			err, _ := clusterNodeSshKeys.GetKeysDataSecret()
			Expect(err).To(BeNil())
		})
		It("is persisted returns false", func() {
			result, err := clusterNodeSshKeys.IsPersistedToSecret()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})
		It("fetch persisted keys from secret returns an error", func() {
			Expect(clusterNodeSshKeys.FetchPersistedKeysFromSecret()).ToNot(Succeed())
		})
	})

	Context("when ssh keys is set to context", func() {
		BeforeEach(func() {
			objects := []client.Object{
				cluster,
				kubevirtCluster,
			}
			fakeClient = fake.NewClientBuilder().WithScheme(testing.SetupScheme()).WithObjects(objects...).Build()
			clusterNodeSshKeys = ssh.ClusterNodeSshKeys{
				Client:         fakeClient,
				ClusterContext: clusterContext,
			}
		})
		It("should generate, persist, fetch keys succeeds", func() {
			Expect(clusterNodeSshKeys.GenerateNewKeys()).To(Succeed())
			sshKeysDataSecret, err := clusterNodeSshKeys.PersistKeysToSecret()
			Expect(err).NotTo(HaveOccurred())
			Expect(sshKeysDataSecret.Name).To(Equal("test-kubevirt-cluster-ssh-keys"))
			clusterContext.KubevirtCluster.Spec.SshKeys = infrav1.SSHKeys{
				ConfigRef: &corev1.ObjectReference{
					APIVersion: sshKeysDataSecret.APIVersion,
					Kind:       sshKeysDataSecret.Kind,
					Name:       sshKeysDataSecret.Name,
					Namespace:  sshKeysDataSecret.Namespace,
					UID:        sshKeysDataSecret.UID,
				},
				DataSecretName: &sshKeysDataSecret.Name,
			}
			secret, _ := clusterNodeSshKeys.GetKeysDataSecret()
			Expect(secret).NotTo(BeNil())
			result, err := clusterNodeSshKeys.IsPersistedToSecret()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
			Expect(clusterNodeSshKeys.FetchPersistedKeysFromSecret()).To(Succeed())
		})
	})

	Context("when the ssh keys secret cannot be read", func() {
		newKeys := func(funcs interceptor.Funcs) *ssh.ClusterNodeSshKeys {
			secretName := "own-keys"
			ownKeysCluster := testing.NewKubevirtCluster(clusterName, kubevirtClusterName)
			ownKeysCluster.Spec.SshKeys.DataSecretName = &secretName

			return ssh.NewClusterNodeSshKeys(&context.ClusterContext{
				Context:         gocontext.TODO(),
				Cluster:         cluster,
				KubevirtCluster: ownKeysCluster,
			}, fake.NewClientBuilder().WithScheme(testing.SetupScheme()).WithInterceptorFuncs(funcs).Build())
		}

		It("should report a missing secret as not persisted", func() {
			result, err := newKeys(interceptor.Funcs{}).IsPersistedToSecret()
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return any other error", func() {
			errRead := errors.New("etcdserver: leader changed")
			keys := newKeys(interceptor.Funcs{Get: func(gocontext.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errRead
			}})

			_, err := keys.IsPersistedToSecret()
			Expect(err).To(MatchError(errRead))
			Expect(keys.FetchPersistedKeysFromSecret()).To(MatchError(errRead))
		})
	})
})
