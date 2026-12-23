package controllers_test

import (
	goContext "context"
	"errors"
	"time"

	"github.com/golang/mock/gomock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	"sigs.k8s.io/cluster-api-provider-kubevirt/controllers"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/annotationfilter"
	infraclustermock "sigs.k8s.io/cluster-api-provider-kubevirt/pkg/infracluster/mock"
	"sigs.k8s.io/cluster-api-provider-kubevirt/pkg/testing"
)

var (
	mockCtrl                  *gomock.Controller
	clusterName               string
	kubevirtClusterName       string
	kubevirtCluster           *infrav1.KubevirtCluster
	kubeconfigNamespace       string
	cluster                   *clusterv1.Cluster
	fakeClient                ctrlclient.Client
	kubevirtClusterReconciler controllers.KubevirtClusterReconciler
	fakeContext               = goContext.TODO()
	testLogger                = ctrl.Log.WithName("test")
	infraClusterMock          *infraclustermock.MockInfraCluster
)

var _ = Describe("Reconcile", func() {

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		infraClusterMock = infraclustermock.NewMockInfraCluster(mockCtrl)
	})

	setupClient := func(objects []ctrlclient.Object) {
		fakeClient = ctrlfake.NewClientBuilder().
			WithScheme(testing.SetupScheme()).
			WithObjects(objects...).
			WithStatusSubresource(objects...).
			Build()
		kubevirtClusterReconciler = controllers.KubevirtClusterReconciler{
			Client:              fakeClient,
			InfraCluster:        infraClusterMock,
			APIReader:           fakeClient,
			Log:                 testLogger,
			ExcludedAnnotations: annotationfilter.New([]string{"example.com/exclude"}),
		}
	}

	Context("reconcile generic cluster", func() {
		BeforeEach(func() {
			clusterName = "test-cluster"
			kubevirtClusterName = "test-kubevirt-cluster"
			kubevirtCluster = testing.NewKubevirtCluster(kubevirtClusterName, kubevirtClusterName)
			cluster = testing.NewCluster(kubevirtClusterName, kubevirtCluster)
			objects := []ctrlclient.Object{
				cluster,
				kubevirtCluster,
			}
			fakeClient = ctrlfake.NewClientBuilder().WithScheme(testing.SetupScheme()).WithObjects(objects...).Build()
		})

		AfterEach(func() {})

		It("should create cluster", func() {
			objects := []ctrlclient.Object{
				cluster,
				kubevirtCluster,
			}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(gomock.Any(), gomock.Any(), gomock.Any()).Return(fakeClient, kubevirtCluster.Namespace, nil)

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should not create cluster when namespace and kubevirtCluster is not specified", func() {
			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: "",
					Name:      "",
				},
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should not create cluster when invalid namespace and kubevirtCluster is specified", func() {
			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: "Invalid Namespace",
					Name:      "Invalid Name",
				},
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should not add a finalizer to a cluster carrying an excluded annotation", func() {
			kubevirtCluster.Annotations = map[string]string{
				"example.com/exclude": "true",
			}
			setupClient([]ctrlclient.Object{kubevirtCluster})

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Finalizers).To(BeEmpty())
		})
	})

	Context("reconcile a cluster with finalizer set", func() {
		BeforeEach(func() {
			clusterName = "test-cluster"
			kubevirtClusterName = "test-kubevirt-cluster"
			kubevirtCluster = testing.NewKubevirtCluster(kubevirtClusterName, kubevirtClusterName)
			kubevirtCluster.Finalizers = []string{infrav1.ClusterFinalizer}
			cluster = testing.NewCluster(kubevirtClusterName, kubevirtCluster)
		})

		AfterEach(func() {})

		It("should throw an error when reconciling unhandled clusters. ", func() {
			objects := []ctrlclient.Object{
				cluster,
				kubevirtCluster,
			}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(gomock.Any(), gomock.Any(), gomock.Any()).Return(fakeClient, kubevirtCluster.Namespace, nil)

			_, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			// Load Balancer service is not ready yet.
			Expect(err).Should(HaveOccurred())
		})

		It("should keep the ssh keys secret set by the user when it cannot be read", func() {
			secretName := "own-keys"
			kubevirtCluster.Spec.SshKeys.DataSecretName = &secretName
			kubevirtCluster.Spec.ControlPlaneEndpoint.Host = "192.0.2.1"
			setupClient([]ctrlclient.Object{cluster, kubevirtCluster})
			infraClusterMock.EXPECT().GenerateInfraClusterClient(gomock.Any(), gomock.Any(), gomock.Any()).Return(fakeClient, kubevirtCluster.Namespace, nil)

			errRead := errors.New("etcdserver: leader changed")
			failed := false
			kubevirtClusterReconciler.Client = interceptor.NewClient(fakeClient.(ctrlclient.WithWatch), interceptor.Funcs{
				Get: func(ctx goContext.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok && !failed {
						failed = true
						return errRead
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			_, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(kubevirtCluster)})
			Expect(err).Should(MatchError(errRead))

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Spec.SshKeys.DataSecretName).To(HaveValue(Equal(secretName)))
		})
	})

	Context("reconcile cluster with finalizer and deletion time stamp", func() {
		BeforeEach(func() {
			clusterName = "test-cluster"
			kubevirtClusterName = "test-kubevirt-cluster"
			kubevirtCluster = testing.NewKubevirtCluster(kubevirtClusterName, kubevirtClusterName)
			kubevirtCluster.Finalizers = []string{infrav1.ClusterFinalizer}
			kubevirtCluster.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			cluster = testing.NewCluster(kubevirtClusterName, kubevirtCluster)
		})

		AfterEach(func() {})

		It("should succeed with the kubevirt cluster being deleted.", func() {
			objects := []ctrlclient.Object{
				cluster,
				kubevirtCluster,
			}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(gomock.Any(), gomock.Any(), gomock.Any()).Return(fakeClient, kubevirtCluster.Namespace, nil)

			namespacedName := ctrlclient.ObjectKey{
				Namespace: kubevirtCluster.Namespace,
				Name:      kubevirtCluster.Name,
			}

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: namespacedName,
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			kvc := &infrav1.KubevirtCluster{}
			err = fakeClient.Get(fakeContext, namespacedName, kvc)
			Expect(err).Should(HaveOccurred())
		})
	})

	Context("reconcile cluster topology during namespace deletion", func() {
		BeforeEach(func() {
			clusterName = "test-cluster"
			kubevirtClusterName = "test-kubevirt-cluster"
			kubevirtCluster = testing.NewKubevirtCluster(kubevirtClusterName, kubevirtClusterName)
			kubevirtCluster.Finalizers = []string{infrav1.ClusterFinalizer}
			kubevirtCluster.Spec.InfraClusterSecretRef = &corev1.ObjectReference{
				Name: "infra-cluster-credentials",
			}
			cluster = testing.NewCluster(kubevirtClusterName, kubevirtCluster)
		})

		It("records infra resources as owner-namespace-local when both clients resolve the same infra secret UID", func() {
			infraSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "infra-cluster-credentials",
					Namespace: kubevirtCluster.Namespace,
					UID:       types.UID("management-cluster-secret"),
				},
			}
			objects := []ctrlclient.Object{cluster, kubevirtCluster, infraSecret}
			setupClient(objects)
			infraClient := ctrlfake.NewClientBuilder().
				WithScheme(testing.SetupScheme()).
				WithObjects(infraSecret).
				Build()
			infraClusterMock.EXPECT().GenerateInfraClusterClient(
				kubevirtCluster.Spec.InfraClusterSecretRef,
				kubevirtCluster.Namespace,
				fakeContext,
			).Return(infraClient, kubevirtCluster.Namespace, nil)

			_, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).Should(HaveOccurred())

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Status.InfraResourcesInOwnerNamespace).To(BeTrue())
		})

		It("does not record infra resources as owner-namespace-local for a different infra cluster", func() {
			managementSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "infra-cluster-credentials",
					Namespace: kubevirtCluster.Namespace,
					UID:       types.UID("management-cluster-secret"),
				},
			}
			externalSecret := managementSecret.DeepCopy()
			externalSecret.UID = types.UID("external-cluster-secret")
			objects := []ctrlclient.Object{cluster, kubevirtCluster, managementSecret}
			setupClient(objects)
			infraClient := ctrlfake.NewClientBuilder().
				WithScheme(testing.SetupScheme()).
				WithObjects(externalSecret).
				Build()
			infraClusterMock.EXPECT().GenerateInfraClusterClient(
				kubevirtCluster.Spec.InfraClusterSecretRef,
				kubevirtCluster.Namespace,
				fakeContext,
			).Return(infraClient, kubevirtCluster.Namespace, nil)

			_, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).Should(HaveOccurred())

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Status.InfraResourcesInOwnerNamespace).To(BeFalse())
		})

		It("removes the finalizer when the owner-local infra secret is missing and the namespace is terminating", func() {
			kubevirtCluster.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			kubevirtCluster.Status.InfraResourcesInOwnerNamespace = true
			namespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: kubevirtCluster.Namespace},
				Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
			}
			objects := []ctrlclient.Object{cluster, kubevirtCluster, namespace}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(
				kubevirtCluster.Spec.InfraClusterSecretRef,
				kubevirtCluster.Namespace,
				fakeContext,
			).Return(nil, "", apierrors.NewNotFound(corev1.Resource("secrets"), "infra-cluster-credentials"))

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), &infrav1.KubevirtCluster{})).NotTo(Succeed())
		})

		It("keeps the finalizer when the namespace is active", func() {
			kubevirtCluster.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			kubevirtCluster.Status.InfraResourcesInOwnerNamespace = true
			namespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: kubevirtCluster.Namespace},
				Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
			}
			objects := []ctrlclient.Object{cluster, kubevirtCluster, namespace}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(
				kubevirtCluster.Spec.InfraClusterSecretRef,
				kubevirtCluster.Namespace,
				fakeContext,
			).Return(nil, "", apierrors.NewNotFound(corev1.Resource("secrets"), "infra-cluster-credentials"))

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).Should(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(infrav1.ClusterFinalizer))
		})

		It("keeps the finalizer when the infra topology was not recorded as owner-namespace-local", func() {
			kubevirtCluster.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			namespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: kubevirtCluster.Namespace},
				Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
			}
			objects := []ctrlclient.Object{cluster, kubevirtCluster, namespace}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(
				kubevirtCluster.Spec.InfraClusterSecretRef,
				kubevirtCluster.Namespace,
				fakeContext,
			).Return(nil, "", apierrors.NewNotFound(corev1.Resource("secrets"), "infra-cluster-credentials"))

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).Should(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(infrav1.ClusterFinalizer))
		})

		It("keeps the finalizer when the load balancer namespace is external", func() {
			kubevirtCluster.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			kubevirtCluster.Status.InfraResourcesInOwnerNamespace = true
			kubevirtCluster.Spec.ControlPlaneServiceTemplate.ObjectMeta.Namespace = "external-lb-namespace"
			namespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: kubevirtCluster.Namespace},
				Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
			}
			objects := []ctrlclient.Object{cluster, kubevirtCluster, namespace}
			setupClient(objects)
			infraClusterMock.EXPECT().GenerateInfraClusterClient(
				kubevirtCluster.Spec.InfraClusterSecretRef,
				kubevirtCluster.Namespace,
				fakeContext,
			).Return(nil, "", apierrors.NewNotFound(corev1.Resource("secrets"), "infra-cluster-credentials"))

			result, err := kubevirtClusterReconciler.Reconcile(fakeContext, ctrl.Request{
				NamespacedName: ctrlclient.ObjectKey{
					Namespace: kubevirtCluster.Namespace,
					Name:      kubevirtCluster.Name,
				},
			})
			Expect(err).Should(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(10 * time.Second))

			updated := &infrav1.KubevirtCluster{}
			Expect(fakeClient.Get(fakeContext, ctrlclient.ObjectKeyFromObject(kubevirtCluster), updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(infrav1.ClusterFinalizer))
		})
	})

	Context("Compute Control Plane LB service namespace values precedence before it's created", func() {
		BeforeEach(func() {
			clusterName = "test-cluster"
			kubevirtClusterName = "test-kubevirt-cluster"
			kubeconfigNamespace = "kubeconfig-namespace"
			cluster = testing.NewCluster(kubevirtClusterName, kubevirtCluster)
		})

		AfterEach(func() {})

		It("should use provided LB namespace if its set", func() {
			kubevirtCluster = testing.NewKubevirtClusterWithNamespacedLB(kubevirtClusterName, kubevirtClusterName, "lb-namespace")
			ns := controllers.GetLoadBalancerNamespace(kubevirtCluster, kubeconfigNamespace)
			Expect(ns).To(Equal("lb-namespace"))
		})
		It("should use kubeconfig namespace if LB namespace is not set", func() {
			kubevirtCluster = testing.NewKubevirtClusterWithNamespacedLB(kubevirtClusterName, kubevirtClusterName, "")
			ns := controllers.GetLoadBalancerNamespace(kubevirtCluster, kubeconfigNamespace)
			Expect(ns).To(Equal(kubeconfigNamespace))
		})
	})
})
