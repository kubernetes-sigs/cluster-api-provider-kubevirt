package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	policy "k8s.io/api/policy/v1beta1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kind/pkg/cluster/constants"

	infrav1 "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
)

const (
	testFinalizer      = "infrastructure.cluster.x-k8s.io/holdForTestFinalizer"
	calicoManifestsUrl = "https://raw.githubusercontent.com/projectcalico/calico/v3.31.4/manifests/calico.yaml"

	externalSecretName      = "external-infra-kubeconfig"
	externalSecretNamespace = "capk-system"
)

var _ = Describe("CreateCluster", func() {

	var tmpDir string
	var manifestsFile string
	var tenantKubeconfigFile string
	var namespace string
	var tenantAccessor tenantClusterAccess

	BeforeEach(func(ctx context.Context) {
		var err error

		tmpDir, err = os.MkdirTemp(WorkingDir, "creation-tests")
		Expect(err).ToNot(HaveOccurred())

		manifestsFile = filepath.Join(tmpDir, "manifests.yaml")
		tenantKubeconfigFile = filepath.Join(tmpDir, "tenant-kubeconfig.yaml")

		namespace = "e2e-test-create-cluster-" + rand.String(6)

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		tenantAccessor = newTenantClusterAccess(namespace, tenantKubeconfigFile)
		Expect(k8sclient.Create(ctx, ns)).To(Succeed())
	})

	AfterEach(func(ctx context.Context) {
		defer func() {
			// Best effort cleanup of remaining artifacts by deleting namespace
			By("removing namespace")
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: namespace,
				},
			}

			DeleteAndWait(ctx, k8sclient, ns, 120)

		}()

		Expect(os.RemoveAll(tmpDir)).To(Succeed())

		Expect(tenantAccessor.stopForwardingTenantAPI()).To(Succeed())

		By("removing cluster")
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      "kvcluster",
			},
		}
		DeleteAndWait(ctx, k8sclient, cluster, 120)

		externalInfraSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      externalSecretName,
				Namespace: externalSecretNamespace,
			},
		}

		DeleteAndWait(ctx, k8sclient, externalInfraSecret, 20)
	})

	waitForBootstrappedMachines := func(ctx context.Context) {
		Eventually(func(g Gomega) {
			machineList := &infrav1.KubevirtMachineList{}
			g.Expect(
				k8sclient.List(ctx, machineList, client.InNamespace(namespace)),
			).To(Succeed())

			g.Expect(machineList.Items).ToNot(BeEmpty(), "expecting a non-empty list of machines")

			for _, machine := range machineList.Items {
				g.Expect(conditions.IsTrue(&machine, infrav1.BootstrapExecSucceededCondition)).To(
					BeTrue(),
					"still waiting on a kubevirt machine with bootstrap succeeded condition",
				)
			}
		}).WithOffset(1).
			WithTimeout(10*time.Minute).
			WithPolling(5*time.Second).
			Should(Succeed(), "kubevirt machines should have bootstrap succeeded condition")
	}

	markExternalKubeVirtClusterReady := func(ctx context.Context, clusterName string, namespace string) {
		By("Ensuring no other controller is managing the kvcluster's status")
		Consistently(func(g Gomega) error {
			kvCluster := &infrav1.KubevirtCluster{}
			key := client.ObjectKey{Namespace: namespace, Name: clusterName}
			g.Expect(k8sclient.Get(ctx, key, kvCluster)).To(Succeed())

			g.Expect(kvCluster.Finalizers).To(BeEmpty())
			g.Expect(kvCluster.Status.Ready).To(BeFalse())
			g.Expect(kvCluster.Status.FailureDomains).To(BeEmpty())
			g.Expect(kvCluster.Status.Conditions).To(BeEmpty())

			return nil
		}, 30*time.Second, 5*time.Second).Should(Succeed())

		By("Setting creating load balancer on kvcluster object")

		lbService := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      clusterName + "-lb",
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeClusterIP,
				Ports: []corev1.ServicePort{
					{
						Port:       6443,
						Protocol:   corev1.ProtocolTCP,
						TargetPort: intstr.FromInt32(6443),
					},
				},
				Selector: map[string]string{
					"cluster.x-k8s.io/role":         constants.ControlPlaneNodeRoleValue,
					"cluster.x-k8s.io/cluster-name": clusterName,
				},
			},
		}
		Expect(k8sclient.Create(ctx, lbService)).To(Succeed())

		By("getting IP of load balancer")

		lbIP := ""
		Eventually(func(g Gomega) {
			updatedLB := &corev1.Service{}
			key := client.ObjectKey{Namespace: namespace, Name: lbService.Name}
			g.Expect(k8sclient.Get(ctx, key, updatedLB)).To(Succeed())
			g.Expect(updatedLB.Spec.ClusterIP).ToNot(BeEmpty(), "still waiting on lb ip")
			lbIP = updatedLB.Spec.ClusterIP
		}, 30*time.Second, 5*time.Second).Should(Succeed(), "lb should have provided an ip")

		By("Setting ready and provisioned on kvcluster object")
		kvCluster := &infrav1.KubevirtCluster{}
		key := client.ObjectKey{Namespace: namespace, Name: clusterName}
		Expect(k8sclient.Get(ctx, key, kvCluster)).To(Succeed())

		kvCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
			Host: lbIP,
			Port: 6443,
		}
		Expect(k8sclient.Update(ctx, kvCluster)).To(Succeed())

		conditions.Set(kvCluster, metav1.Condition{
			Type:   infrav1.LoadBalancerAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: "LoadBalancerAvailable",
		})
		provisioned := true
		kvCluster.Status.Ready = true
		kvCluster.Status.Initialization = &infrav1.KubevirtClusterInitializationStatus{
			Provisioned: &provisioned,
		}

		Expect(k8sclient.Status().Update(ctx, kvCluster)).To(Succeed())

		Eventually(func(g Gomega, ctx context.Context) bool {
			g.Expect(k8sclient.Get(ctx, key, kvCluster)).To(Succeed())
			return kvCluster.Status.Ready &&
				kvCluster.Status.Initialization != nil &&
				*kvCluster.Status.Initialization.Provisioned
		}).WithContext(ctx).
			WithTimeout(5*time.Minute).
			WithPolling(10*time.Second).
			Should(BeTrueBecause("kvCluster should report ready and provisioned"), printObjFunc(kvCluster))
	}

	waitForMachineReadiness := func(ctx context.Context, numExpectedReady int, numExpectedNotReady int) {
		Eventually(func(g Gomega) {
			readyCount := 0
			notReadyCount := 0

			machineList := &infrav1.KubevirtMachineList{}
			g.Expect(k8sclient.List(ctx, machineList, client.InNamespace(namespace))).To(Succeed())

			g.Expect(machineList.Items).ToNot(BeEmpty(), "expecting a non-empty list of machines")

			for _, machine := range machineList.Items {
				if machine.Status.Ready {
					readyCount++
				} else {
					notReadyCount++
				}
			}
			g.Expect(readyCount).To(Equal(numExpectedReady), "Expected %d ready, but got %d", numExpectedReady, readyCount)
			g.Expect(notReadyCount).To(Equal(numExpectedNotReady), "Expected %d not ready, but got %d", numExpectedNotReady, notReadyCount)
		}).WithOffset(1).
			WithTimeout(10*time.Minute).
			WithPolling(5*time.Second).
			Should(Succeed(), "waiting for expected readiness.")
	}

	waitForTenantPods := func(ctx context.Context) {

		By(fmt.Sprintf("Perform Port Forward using controlplane vmi in namespace %s", namespace))
		Expect(tenantAccessor.startForwardingTenantAPI(ctx, k8sclient)).To(Succeed())

		By("Create client to access the tenant cluster")
		clientSet, err := tenantAccessor.generateClient()
		Expect(err).ToNot(HaveOccurred())

		Eventually(func(g Gomega) []string {
			podList, err := clientSet.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{})
			g.Expect(err).ToNot(HaveOccurred())

			var offlinePodList []string
			for _, pod := range podList.Items {
				if pod.Status.Phase != corev1.PodRunning {
					offlinePodList = append(offlinePodList, pod.Name)
				}
			}

			return offlinePodList
		}).WithOffset(1).
			WithTimeout(8*time.Minute).
			WithPolling(5*time.Second).
			Should(BeEmpty(), "waiting for pods to hit Running phase.")

	}

	waitForTenantAccess := func(ctx context.Context, numExpectedNodes int) *kubernetes.Clientset {
		GinkgoHelper()

		By(fmt.Sprintf("Perform Port Forward using controlplane vmi in namespace %s", namespace))
		Expect(tenantAccessor.startForwardingTenantAPI(ctx, k8sclient)).To(Succeed())

		By("Create client to access the tenant cluster")
		clientSet, err := tenantAccessor.generateClient()
		Expect(err).ToNot(HaveOccurred())

		Eventually(func(g Gomega) []corev1.Node {

			nodeList, err := clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			g.Expect(err).ToNot(HaveOccurred())
			return nodeList.Items
		}).WithTimeout(10*time.Minute).
			WithPolling(10*time.Second).
			Should(HaveLen(numExpectedNodes), "waiting for expected readiness.")

		return clientSet
	}

	waitForNodeReadiness := func(ctx context.Context) *kubernetes.Clientset {
		GinkgoHelper()

		By(fmt.Sprintf("Perform Port Forward using controlplane vmi in namespace %s", namespace))
		Expect(tenantAccessor.startForwardingTenantAPI(ctx, k8sclient)).To(Succeed())

		By("Create client to access the tenant cluster")
		clientSet, err := tenantAccessor.generateClient()
		Expect(err).ToNot(HaveOccurred())

		Eventually(func(g Gomega) error {

			nodeList, err := clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			g.Expect(err).ToNot(HaveOccurred())

			for _, node := range nodeList.Items {

				ready := false
				networkAvailable := false
				for _, cond := range node.Status.Conditions {
					if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
						ready = true
					} else if cond.Type == corev1.NodeNetworkUnavailable && cond.Status == corev1.ConditionFalse {
						networkAvailable = true
					}
				}

				if !ready {
					return fmt.Errorf("waiting on node %s to become ready", node.Name)
				} else if !networkAvailable {
					return fmt.Errorf("waiting on node %s to have network availablity", node.Name)
				}
			}

			return nil
		}).WithTimeout(10*time.Minute).
			WithPolling(10*time.Second).
			Should(Succeed(), "ensure healthy nodes.")

		return clientSet
	}

	installCalicoCNI := func() {
		cmd := exec.Command(KubectlPath, "--kubeconfig", tenantKubeconfigFile, "--insecure-skip-tls-verify", "--validate=false", "--server", fmt.Sprintf("https://localhost:%d", tenantAccessor.tenantApiPort), "apply", "-f", calicoManifestsUrl)
		_, stderr := RunCmd(cmd)
		if len(stderr) > 0 {
			GinkgoLogr.Info("Warning", "clusterctl's stderr", string(stderr))
		}
	}

	waitForNodeUpdate := func(ctx context.Context) {
		Eventually(func(g Gomega) {
			machineList := &infrav1.KubevirtMachineList{}
			g.Expect(
				k8sclient.List(ctx, machineList, client.InNamespace(namespace)),
			).To(Succeed())

			for _, machine := range machineList.Items {
				g.Expect(machine.Status.NodeUpdated).
					To(
						BeTrue(),
						"Still waiting on machine %s to have node provider id updated", machine.Name,
					)
			}
		}, 5*time.Minute, 5*time.Second).Should(Succeed(), "waiting for expected readiness.")
	}

	waitForControlPlane := func(ctx context.Context) {
		By("Waiting on cluster's control plane to initialize")
		Eventually(func(g Gomega) {
			cluster := &clusterv1.Cluster{}
			key := client.ObjectKey{Namespace: namespace, Name: "kvcluster"}
			g.Expect(k8sclient.Get(ctx, key, cluster)).To(Succeed())
			g.Expect(conditions.IsTrue(cluster, clusterv1.ClusterControlPlaneInitializedCondition)).To(
				BeTrue(),
				"still waiting on controlPlaneReady condition to be true",
			)
		}).WithOffset(1).
			WithTimeout(20*time.Minute).
			WithPolling(5*time.Second).
			Should(Succeed(), "cluster should have control plane initialized")

		By("Waiting on cluster's control plane to be ready")
		Eventually(func(g Gomega) {
			cluster := &clusterv1.Cluster{}
			key := client.ObjectKey{Namespace: namespace, Name: "kvcluster"}
			g.Expect(k8sclient.Get(ctx, key, cluster)).To(Succeed())
			g.Expect(conditions.IsTrue(cluster, clusterv1.ClusterControlPlaneAvailableCondition)).To(
				BeTrue(),
				"still waiting on controlPlaneInitialized condition to be true",
			)
		}).WithOffset(1).
			WithTimeout(15*time.Minute).
			WithPolling(5*time.Second).
			Should(Succeed(), "cluster should have control plane initialized")
	}

	injectKubevirtClusterExternallyManagedAnnotation := func(yamlStr string) string {
		strs := strings.Split(yamlStr, "\n")

		labelInjection := `  annotations:
    cluster.x-k8s.io/managed-by: external
`
		newString := ""
		for i, s := range strs {
			if strings.Contains(s, "metadata:") && i > 0 && strings.Contains(strs[i-1], "kind: KubevirtCluster") {
				newString = newString + s + "\n" + labelInjection
			} else {
				newString = newString + s + "\n"
			}
		}

		return newString
	}

	chooseWorkerVMI := func(ctx context.Context) *kubevirtv1.VirtualMachineInstance {
		vmiList := &kubevirtv1.VirtualMachineInstanceList{}
		Expect(k8sclient.List(ctx, vmiList, client.InNamespace(namespace))).To(Succeed())

		var chosenVMI *kubevirtv1.VirtualMachineInstance
		for _, vmi := range vmiList.Items {
			if strings.Contains(vmi.Name, "-md-0") {
				chosenVMI = &vmi
				break
			}
		}
		Expect(chosenVMI).ToNot(BeNil())
		return chosenVMI
	}

	getVMIPod := func(ctx context.Context, vmi *kubevirtv1.VirtualMachineInstance) *corev1.Pod {

		podList := &corev1.PodList{}
		Expect(k8sclient.List(ctx, podList, client.InNamespace(namespace))).To(Succeed())

		var chosenPod *corev1.Pod
		for _, pod := range podList.Items {
			if pod.Status.Phase != corev1.PodRunning {
				continue
			}

			vmName, ok := pod.Labels["kubevirt.io/vm"]
			if !ok {
				continue
			} else if vmName == vmi.Name {
				chosenPod = &pod
				break
			}
		}
		Expect(chosenPod).ToNot(BeNil())
		return chosenPod
	}

	waitForRemoval := func(ctx context.Context, obj client.Object, timeoutSeconds uint) {
		GinkgoHelper()
		key := client.ObjectKeyFromObject(obj)
		Eventually(func() error {
			err := k8sclient.Get(ctx, key, obj)
			if err != nil && k8serrors.IsNotFound(err) {
				return nil
			} else if err != nil {
				return err
			}

			return fmt.Errorf("waiting on object %s to be deleted", key)
		}).WithTimeout(time.Duration(timeoutSeconds)*time.Second).
			WithPolling(1*time.Second).
			Should(Succeed(), printObjFunc(obj))
	}

	// createExternalInfraSecret simulates external infrastructure: the
	// kubeconfig points to the same cluster, which is okay for the sake of
	// the tests.
	createExternalInfraSecret := func(ctx context.Context) {
		GinkgoHelper()

		kubeconfig, err := os.ReadFile(os.Getenv("KUBECONFIG"))
		Expect(err).ToNot(HaveOccurred())
		// replace api server url with default server value, so it's routable from CAPK pod
		kubeconfigStr := string(kubeconfig)
		m := regexp.MustCompile("(?m:(.*?server:).*$)")
		kubeconfigStr = m.ReplaceAllString(kubeconfigStr, "${1} https://kubernetes.default")
		externalInfraSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      externalSecretName,
				Namespace: externalSecretNamespace,
			},
			Data: map[string][]byte{
				"namespace":  []byte(namespace),
				"kubeconfig": []byte(kubeconfigStr),
			},
		}
		Expect(k8sclient.Create(ctx, externalInfraSecret)).To(Succeed())
	}

	createClusterFromTemplate := func(template string, mutators ...func([]byte) []byte) {
		GinkgoHelper()

		By("generating cluster manifests from " + template)
		cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
			"--target-namespace", namespace,
			"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
			"--control-plane-machine-count=1",
			"--worker-machine-count=1",
			"--from", template)
		stdout, stderr := RunCmd(cmd)
		if len(stderr) > 0 {
			GinkgoLogr.Info("Warning", "clusterctl's stderr", string(stderr))
		}
		for _, mutate := range mutators {
			stdout = mutate(stdout)
		}
		Expect(os.WriteFile(manifestsFile, stdout, 0644)).To(Succeed())

		By("posting cluster manifests")
		cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
		RunCmd(cmd)
	}

	postDefaultMHC := func(ctx context.Context, clusterName string) {
		maxUnhealthy := intstr.FromString("100%")
		nodeStartupTimeout := int32(600)
		unhealthyTimeout := int32(300)
		mhc := &clusterv1.MachineHealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "testmhc",
				Namespace: namespace,
			},
			Spec: clusterv1.MachineHealthCheckSpec{
				ClusterName: clusterName,
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"cluster.x-k8s.io/cluster-name": clusterName,
					},
				},
				Checks: clusterv1.MachineHealthCheckChecks{
					NodeStartupTimeoutSeconds: &nodeStartupTimeout,
					UnhealthyNodeConditions: []clusterv1.UnhealthyNodeCondition{
						{
							Type:           corev1.NodeReady,
							Status:         corev1.ConditionFalse,
							TimeoutSeconds: &unhealthyTimeout,
						},
						{
							Type:           corev1.NodeReady,
							Status:         corev1.ConditionUnknown,
							TimeoutSeconds: &unhealthyTimeout,
						},
					},
				},
				Remediation: clusterv1.MachineHealthCheckRemediation{
					TriggerIf: clusterv1.MachineHealthCheckRemediationTriggerIf{
						UnhealthyLessThanOrEqualTo: &maxUnhealthy,
					},
				},
			},
		}

		Expect(k8sclient.Create(ctx, mhc)).To(Succeed())
	}

	validationVMTemplate := func() infrav1.VirtualMachineTemplateSpec {
		return infrav1.VirtualMachineTemplateSpec{
			Spec: kubevirtv1.VirtualMachineSpec{
				Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{},
			},
		}
	}

	It("rejects invalid cloud-init network data configuration", Label("apiValidation"), func(ctx context.Context) {
		machine := &infrav1.KubevirtMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "cloud-init-validation", Namespace: namespace},
			Spec: infrav1.KubevirtMachineSpec{
				VirtualMachineTemplate: validationVMTemplate(),
				CloudInit: &infrav1.CloudInitSpec{
					DataSource:           infrav1.CloudInitDataSourceNoCloud,
					NetworkDataSecretRef: &corev1.LocalObjectReference{},
				},
			},
		}
		err := k8sclient.Create(ctx, machine)
		Expect(k8serrors.IsInvalid(err)).To(BeTrue(), "expected API validation rejection, got %v", err)
		Expect(err.Error()).To(ContainSubstring("networkDataSecretRef.name must not be empty"))

		machine.Spec.CloudInit.NetworkDataSecretRef.Name = "network-data"
		machine.Spec.CloudInit.NetworkData = ptr.To("version: 2")
		err = k8sclient.Create(ctx, machine)
		Expect(k8serrors.IsInvalid(err)).To(BeTrue(), "expected API validation rejection, got %v", err)
		Expect(err.Error()).To(ContainSubstring("networkData and networkDataSecretRef are mutually exclusive"))

		By("requiring an explicit data source as soon as network data is set")
		for _, cloudInit := range []*infrav1.CloudInitSpec{
			{NetworkData: ptr.To("version: 2")},
			{NetworkDataSecretRef: &corev1.LocalObjectReference{Name: "network-data"}},
		} {
			machine.Spec.CloudInit = cloudInit
			err = k8sclient.Create(ctx, machine)
			Expect(k8serrors.IsInvalid(err)).To(BeTrue(), "expected API validation rejection, got %v", err)
			Expect(err.Error()).To(ContainSubstring("dataSource must be set explicitly"))
		}

		By("limiting the size of inline network data")
		machine.Spec.CloudInit = &infrav1.CloudInitSpec{
			DataSource:  infrav1.CloudInitDataSourceNoCloud,
			NetworkData: ptr.To("version: 2\n# " + strings.Repeat("x", 16384)),
		}
		err = k8sclient.Create(ctx, machine)
		Expect(k8serrors.IsInvalid(err)).To(BeTrue(), "expected API validation rejection, got %v", err)
		Expect(err.Error()).To(ContainSubstring("networkData"))

		By("rejecting inline network data that is not well formed for its data source")
		machine.Spec.CloudInit = &infrav1.CloudInitSpec{
			DataSource:  infrav1.CloudInitDataSourceConfigDrive,
			NetworkData: ptr.To("version: 2"),
		}
		err = k8sclient.Create(ctx, machine)
		Expect(k8serrors.IsForbidden(err)).To(BeTrue(), "expected webhook rejection, got %v", err)
		Expect(err.Error()).To(ContainSubstring("must be a JSON object in the OpenStack network_data.json format"))

		template := &infrav1.KubevirtMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "cloud-init-validation", Namespace: namespace},
			Spec: infrav1.KubevirtMachineTemplateSpec{
				Template: infrav1.KubevirtMachineTemplateResource{
					Spec: infrav1.KubevirtMachineSpec{
						VirtualMachineTemplate: validationVMTemplate(),
						CloudInit: &infrav1.CloudInitSpec{
							DataSource:  infrav1.CloudInitDataSourceNoCloud,
							NetworkData: ptr.To("- not\n- a mapping\n"),
						},
					},
				},
			},
		}
		err = k8sclient.Create(ctx, template)
		Expect(k8serrors.IsForbidden(err)).To(BeTrue(), "expected webhook rejection, got %v", err)
		Expect(err.Error()).To(ContainSubstring("must be a YAML mapping in the cloud-init network configuration format"))
	})

	DescribeTable("validates cloud-init immutability through the API", Label("apiValidation"),
		func(ctx context.Context, initial *infrav1.CloudInitSpec, updated *infrav1.CloudInitSpec, rejected bool) {
			machine := &infrav1.KubevirtMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "cloud-init-validation", Namespace: namespace},
				Spec: infrav1.KubevirtMachineSpec{
					VirtualMachineTemplate: validationVMTemplate(),
					CloudInit:              initial.DeepCopy(),
				},
			}
			Expect(k8sclient.Create(ctx, machine)).To(Succeed())
			original := machine.DeepCopy()
			machine.Spec.CloudInit = updated.DeepCopy()
			machine.Spec.ProviderID = ptr.To("kubevirt://updated")
			machine.Labels = map[string]string{"test": "updated"}
			err := k8sclient.Update(ctx, machine)
			if rejected {
				Expect(k8serrors.IsInvalid(err)).To(BeTrue(), "expected immutability rejection, got %v", err)
				Expect(err.Error()).To(ContainSubstring("CloudInit"))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
			persisted := &infrav1.KubevirtMachine{}
			Expect(k8sclient.Get(ctx, client.ObjectKeyFromObject(machine), persisted)).To(Succeed())
			if rejected {
				Expect(persisted.Spec).To(Equal(original.Spec))
			} else {
				Expect(persisted.Spec).To(Equal(machine.Spec))
				Expect(persisted.Labels).To(HaveKeyWithValue("test", "updated"))
			}
		},
		Entry("rejects adding cloudInit", nil,
			&infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceNoCloud}, true),
		Entry("rejects removing cloudInit",
			&infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceNoCloud}, nil, true),
		Entry("rejects changing cloudInit",
			&infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceConfigDrive},
			&infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceNoCloud}, true),
		Entry("allows unrelated updates without cloudInit", nil, nil, false),
		Entry("allows unrelated updates with cloudInit",
			&infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceNoCloud},
			&infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceNoCloud}, false),
	)

	It("allows topology dry-run cloud-init template changes but rejects persisted changes", Label("apiValidation"), func(ctx context.Context) {
		template := &infrav1.KubevirtMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "cloud-init-template-validation", Namespace: namespace},
			Spec: infrav1.KubevirtMachineTemplateSpec{
				Template: infrav1.KubevirtMachineTemplateResource{
					Spec: infrav1.KubevirtMachineSpec{
						VirtualMachineTemplate: validationVMTemplate(),
						CloudInit:              &infrav1.CloudInitSpec{DataSource: infrav1.CloudInitDataSourceConfigDrive},
					},
				},
			},
		}
		Expect(k8sclient.Create(ctx, template)).To(Succeed())
		original := template.DeepCopy()
		updated := template.DeepCopy()
		updated.Spec.Template.Spec.CloudInit.DataSource = infrav1.CloudInitDataSourceNoCloud
		updated.Spec.Template.Spec.CloudInit.NetworkData = ptr.To("version: 2")
		Expect(k8sclient.Update(ctx, updated, client.DryRunAll)).To(Succeed())
		Expect(k8sclient.Get(ctx, client.ObjectKeyFromObject(template), template)).To(Succeed())
		Expect(template.Spec).To(Equal(original.Spec))
		err := k8sclient.Update(ctx, updated)
		Expect(k8serrors.IsForbidden(err)).To(BeTrue(), "expected webhook rejection, got %v", err)
		Expect(err.Error()).To(ContainSubstring("KubevirtMachineTemplateSpec is immutable"))
	})

	DescribeTable("creates a simple cluster with ephemeral VMs and cloud-init network data", Label("ephemeralVMs"),
		func(ctx context.Context, dataSource infrav1.CloudInitDataSource) {
			By("generating cluster manifests from example template")
			cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
				"--target-namespace", namespace,
				"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
				"--control-plane-machine-count=1",
				"--worker-machine-count=1",
				"--from", "templates/cluster-template.yaml")
			stdout, stderr := RunCmd(cmd)
			if len(stderr) > 0 {
				GinkgoLogr.Info("Warning", "clusterctl's stderr", string(stderr))
			}

			By("configuring distinct bridged guest addresses and matching network data")
			manifests, networkSecrets, networkDataByMAC, err := cloudInitNetworkDataManifests(stdout, namespace, dataSource)
			Expect(err).ToNot(HaveOccurred())
			for _, networkSecret := range networkSecrets {
				Expect(k8sclient.Create(ctx, networkSecret)).To(Succeed())
			}

			Expect(os.WriteFile(manifestsFile, manifests, 0644)).To(Succeed())

			By("posting cluster manifests example template")
			cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
			RunCmd(cmd)

			By("Waiting for control plane")
			waitForControlPlane(ctx)

			By("Waiting on kubevirt machines to bootstrap")
			waitForBootstrappedMachines(ctx)

			By("checking every machine got a network data secret of its own")
			vmList := &kubevirtv1.VirtualMachineList{}
			Expect(k8sclient.List(ctx, vmList, client.InNamespace(namespace))).To(Succeed())
			Expect(vmList.Items).To(HaveLen(2))
			seenMACs := map[string]bool{}
			for i := range vmList.Items {
				interfaces := vmList.Items[i].Spec.Template.Spec.Domain.Devices.Interfaces
				Expect(interfaces).To(HaveLen(1))
				Expect(networkDataByMAC).To(HaveKey(interfaces[0].MacAddress))
				Expect(seenMACs).ToNot(HaveKey(interfaces[0].MacAddress))
				seenMACs[interfaces[0].MacAddress] = true
				var userDataRef, networkDataRef *corev1.LocalObjectReference
				for _, volume := range vmList.Items[i].Spec.Template.Spec.Volumes {
					if dataSource == infrav1.CloudInitDataSourceNoCloud && volume.CloudInitNoCloud != nil {
						userDataRef = volume.CloudInitNoCloud.UserDataSecretRef
						networkDataRef = volume.CloudInitNoCloud.NetworkDataSecretRef
					}
					if dataSource == infrav1.CloudInitDataSourceConfigDrive && volume.CloudInitConfigDrive != nil {
						userDataRef = volume.CloudInitConfigDrive.UserDataSecretRef
						networkDataRef = volume.CloudInitConfigDrive.NetworkDataSecretRef
					}
				}
				Expect(userDataRef).ToNot(BeNil())
				Expect(networkDataRef).ToNot(BeNil())
				// The VM carries the name of its KubevirtMachine, and so does the network data secret.
				Expect(networkDataRef.Name).To(Equal(vmList.Items[i].Name + "-networkdata"))
				Expect(networkDataRef.Name).ToNot(Equal(userDataRef.Name))

				userDataSecret := &corev1.Secret{}
				Expect(k8sclient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: userDataRef.Name}, userDataSecret)).To(Succeed())
				Expect(userDataSecret.Data).ToNot(HaveKey("networkdata"))

				networkDataSecret := &corev1.Secret{}
				Expect(k8sclient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: networkDataRef.Name}, networkDataSecret)).To(Succeed())
				Expect(networkDataSecret.Data["networkdata"]).To(Equal([]byte(networkDataByMAC[interfaces[0].MacAddress])))
				Expect(networkDataSecret.Immutable).To(HaveValue(BeTrue()))
			}

			By("checking the referenced network data secrets were labelled for clusterctl move")
			for _, networkSecret := range networkSecrets {
				source := &corev1.Secret{}
				Expect(k8sclient.Get(ctx, client.ObjectKeyFromObject(networkSecret), source)).To(Succeed())
				Expect(source.Labels).To(HaveKey("clusterctl.cluster.x-k8s.io/move"))
			}

			By("verifying every guest applied the supplied DNS server")
			kvCluster := &infrav1.KubevirtCluster{}
			Expect(k8sclient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "kvcluster"}, kvCluster)).To(Succeed())
			Expect(kvCluster.Spec.SshKeys.DataSecretName).ToNot(BeNil())
			sshSecret := &corev1.Secret{}
			Expect(k8sclient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: *kvCluster.Spec.SshKeys.DataSecretName}, sshSecret)).To(Succeed())
			Expect(sshSecret.Data["key"]).ToNot(BeEmpty())
			identityFile := filepath.Join(tmpDir, "guest-ssh-key")
			Expect(os.WriteFile(identityFile, sshSecret.Data["key"], 0600)).To(Succeed())
			for _, vm := range vmList.Items {
				Eventually(func(g Gomega) {
					sshCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
					defer cancel()
					cmd := exec.CommandContext(sshCtx, VirtctlPath, "ssh", "-n", namespace,
						"--identity-file="+identityFile,
						"--local-ssh-opts=-o StrictHostKeyChecking=no",
						"--local-ssh-opts=-o UserKnownHostsFile=/dev/null",
						"--local-ssh-opts=-o BatchMode=yes",
						"--local-ssh-opts=-o ConnectTimeout=10",
						"--command=resolvectl dns", "capk@vmi/"+vm.Name)
					output, err := cmd.CombinedOutput()
					g.Expect(err).ToNot(HaveOccurred(), "guest %s: %s", vm.Name, output)
					g.Expect(string(output)).To(MatchRegexp(`(?:^|\s)`+regexp.QuoteMeta(cloudInitDNSServer)+`(?:\s|$)`),
						"guest %s did not apply cloud-init DNS configuration", vm.Name)
				}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			}

			By("Waiting on kubevirt machines to be ready")
			waitForMachineReadiness(ctx, 2, 0)

			By("Waiting for getting access to the tenant cluster")
			waitForTenantAccess(ctx, 2)

			By("posting calico CNI manifests to the guest cluster and waiting for network")
			installCalicoCNI()

			By("Waiting for node readiness")
			waitForNodeReadiness(ctx)

			By("waiting all tenant Pods to be Ready")
			waitForTenantPods(ctx)
		},
		Entry("inline NoCloud", infrav1.CloudInitDataSourceNoCloud),
		Entry("Secret-backed ConfigDrive", infrav1.CloudInitDataSourceConfigDrive),
	)

	It("should remediate a running VMI marked as being in a terminal state", Label("ephemeralVMs", "terminal"), func(ctx context.Context) {
		By("generating cluster manifests from example template")
		cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
			"--target-namespace", namespace,
			"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
			"--control-plane-machine-count=1",
			"--worker-machine-count=1",
			"--from", "templates/cluster-template.yaml")
		stdout, _ := RunCmd(cmd)
		Expect(os.WriteFile(manifestsFile, stdout, 0644)).To(Succeed())

		By("posting cluster manifests example template")
		cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
		RunCmd(cmd)

		By("Waiting for control plane")
		waitForControlPlane(ctx)

		By("Waiting on kubevirt machines to bootstrap")
		waitForBootstrappedMachines(ctx)

		By("Waiting on kubevirt machines to be ready")
		waitForMachineReadiness(ctx, 2, 0)

		By("Waiting for getting access to the tenant cluster")
		waitForTenantAccess(ctx, 2)

		By("creating machine health check")
		postDefaultMHC(ctx, "kvcluster")

		// trigger remediation by marking a running VMI as being in a failed state
		By("Selecting a worker node to remediate")
		chosenVMI := chooseWorkerVMI(ctx)

		By("Setting terminal state on VMI")
		kvmName, ok := chosenVMI.Labels["capk.cluster.x-k8s.io/kubevirt-machine-name"]
		Expect(ok).To(BeTrue())

		chosenVMI.Labels[infrav1.KubevirtMachineVMTerminalLabel] = "marked-terminal-by-func-test"
		Expect(k8sclient.Update(ctx, chosenVMI)).To(Succeed())

		By("Wait for KubeVirtMachine is deleted due to remediation")
		chosenKVM := &infrav1.KubevirtMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      kvmName,
				Namespace: chosenVMI.Namespace,
			},
		}
		waitForRemoval(ctx, chosenKVM, 600)

		By("Waiting on kubevirt new machines to be ready after remediation")
		waitForMachineReadiness(ctx, 2, 0)

		// stop port forwarding before starting new one (in waitForTenantAccess)
		Expect(tenantAccessor.stopForwardingTenantAPI()).To(Succeed())

		By("Waiting for getting access to the tenant cluster")
		waitForTenantAccess(ctx, 2)

		By("posting calico CNI manifests to the guest cluster and waiting for network")
		installCalicoCNI()

		By("Waiting for node readiness")
		waitForNodeReadiness(ctx)

		By("waiting all tenant Pods to be Ready")
		waitForTenantPods(ctx)

	})

	It("should remediate failed unrecoverable VMI ", Label("ephemeralVMs"), func(ctx context.Context) {

		By("generating cluster manifests from example template")
		cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
			"--target-namespace", namespace,
			"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
			"--control-plane-machine-count=1",
			"--worker-machine-count=1",
			"--from", "templates/cluster-template.yaml")
		stdout, _ := RunCmd(cmd)
		Expect(os.WriteFile(manifestsFile, stdout, 0644)).To(Succeed())

		By("posting cluster manifests example template")
		cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
		RunCmd(cmd)

		By("Waiting for control plane")
		waitForControlPlane(ctx)

		By("Waiting on kubevirt machines to bootstrap")
		waitForBootstrappedMachines(ctx)

		By("Waiting on kubevirt machines to be ready")
		waitForMachineReadiness(ctx, 2, 0)

		By("Waiting for getting access to the tenant cluster")
		waitForTenantAccess(ctx, 2)

		By("creating machine health check")
		postDefaultMHC(ctx, "kvcluster")

		// trigger remediation by putting the VMI in a permanent stopped state
		By("Selecting new worker node to remediate")
		chosenVMI := chooseWorkerVMI(ctx)

		By("Setting VM to runstrategy once")
		key := client.ObjectKeyFromObject(chosenVMI)
		chosenVM := &kubevirtv1.VirtualMachine{}
		Expect(k8sclient.Get(ctx, key, chosenVM)).To(Succeed())

		chosenVM.Spec.RunStrategy = ptr.To(kubevirtv1.RunStrategyOnce)
		Expect(k8sclient.Update(ctx, chosenVM)).To(Succeed())

		By("killing the chosen VMI's pod")
		chosenPod := getVMIPod(ctx, chosenVMI)
		DeleteAndWait(ctx, k8sclient, chosenPod, 180)

		By("Wait for KubeVirtMachine is deleted due to remediation")
		kvmName, ok := chosenVMI.Labels["capk.cluster.x-k8s.io/kubevirt-machine-name"]
		Expect(ok).To(BeTrue())
		chosenKVM := &infrav1.KubevirtMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      kvmName,
				Namespace: chosenVMI.Namespace,
			},
		}
		waitForRemoval(ctx, chosenKVM, 10*60)

		// stop port forwarding before starting new one (in waitForTenantAccess)
		Expect(tenantAccessor.stopForwardingTenantAPI()).To(Succeed())

		By("Waiting on kubevirt new machines to be ready after remediation")
		waitForMachineReadiness(ctx, 2, 0)

		By("Waiting for getting access to the tenant cluster")
		waitForTenantAccess(ctx, 2)

	})

	It("creates a simple externally managed cluster ephemeral VMs", Label("ephemeralVMs", "externallyManaged"), func(ctx context.Context) {
		By("generating cluster manifests from example template")
		cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
			"--target-namespace", namespace,
			"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
			"--control-plane-machine-count=1",
			"--worker-machine-count=1",
			"--from", "templates/cluster-template.yaml")
		stdout, _ := RunCmd(cmd)

		modifiedStdOut := injectKubevirtClusterExternallyManagedAnnotation(string(stdout))

		Expect(os.WriteFile(manifestsFile, []byte(modifiedStdOut), 0644)).To(Succeed())

		By("posting cluster manifests example template")
		cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
		RunCmd(cmd)

		By("marking kubevirt cluster as ready to imitate an externally managed cluster")
		markExternalKubeVirtClusterReady(ctx, "kvcluster", namespace)

		By("Waiting for control plane")
		waitForControlPlane(ctx)

		By("Waiting on kubevirt machines to be ready")
		waitForMachineReadiness(ctx, 2, 0)

		By("Waiting for getting access to the tenant cluster")
		waitForTenantAccess(ctx, 2)

		By("Waiting for all tenant nodes to get provider id")
		waitForNodeUpdate(ctx)

		By("Ensuring cluster teardown works without race conditions by deleting namespace")
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		DeleteAndWait(ctx, k8sclient, ns, 120)
	})

	It("creates a simple cluster with persistent VMs, then evict the node", Label("persistentVMs", "eviction"), func(ctx context.Context) {
		By("generating cluster manifests from example template")
		cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
			"--target-namespace", namespace,
			"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
			"--control-plane-machine-count=1",
			"--worker-machine-count=1",
			"--from", "templates/cluster-template-persistent-storage.yaml")
		stdout, _ := RunCmd(cmd)
		Expect(os.WriteFile(manifestsFile, stdout, 0644)).To(Succeed())

		By("posting cluster manifests example template")
		cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
		RunCmd(cmd)

		By("Waiting for control plane")
		waitForControlPlane(ctx)

		By("Waiting on kubevirt machines to bootstrap")
		waitForBootstrappedMachines(ctx)

		By("Waiting on kubevirt machines to be ready")
		waitForMachineReadiness(ctx, 2, 0)

		By("Waiting for getting access to the tenant cluster")
		waitForTenantAccess(ctx, 2)

		By("Selecting a worker node to restart")
		vmiList := &kubevirtv1.VirtualMachineInstanceList{}
		Expect(k8sclient.List(ctx, vmiList, client.InNamespace(namespace))).To(Succeed())

		var chosenVMI *kubevirtv1.VirtualMachineInstance
		for _, vmi := range vmiList.Items {
			if strings.Contains(vmi.Name, "-md-0") {
				chosenVMI = &vmi
				break
			}
		}
		Expect(chosenVMI).ToNot(BeNil())

		By("Set a testFinalizer to hold the VMI deletion so we could check if the machine became not-ready")
		addFinalizerFromVMI(ctx, k8sclient, chosenVMI.Name, namespace)

		By(fmt.Sprintf("By restarting worker node hosted in vmi %s", chosenVMI.Name))
		Expect(k8sclient.Delete(ctx, chosenVMI)).To(Succeed())

		By("Expecting a KubevirtMachine to revert back to ready=false while VM restarts")
		waitForMachineReadiness(ctx, 1, 1)

		deletedVmi := getVmiByKey(ctx, k8sclient, client.ObjectKeyFromObject(chosenVMI))
		removeFinalizerFromVMI(ctx, k8sclient, deletedVmi)

		By("Expecting both KubevirtMachines stabilize to a ready=true again.")
		waitForMachineReadiness(ctx, 2, 0)

		By("Re-establishing port-forward after VMI restart")
		Expect(tenantAccessor.stopForwardingTenantAPI()).To(Succeed())

		By("Waiting for getting access to the tenant cluster")
		clientSet := waitForTenantAccess(ctx, 2)

		By("posting calico CNI manifests to the guest cluster and waiting for network")
		installCalicoCNI()

		By("Waiting for node readiness")
		waitForNodeReadiness(ctx)

		By("waiting all tenant Pods to be Ready")
		waitForTenantPods(ctx)

		vmiName := chosenVMI.Name

		By("read the VMI again after it was recreated")
		recreatedVMI := getRecreatedVMI(ctx, k8sclient, vmiName, namespace, chosenVMI.GetUID())

		Expect(*recreatedVMI.Spec.EvictionStrategy).Should(Equal(kubevirtv1.EvictionStrategyExternal))

		By("Set a testFinalizer to hold the VMI deletion so we could query it after eviction")
		recreatedVMI = addFinalizerFromVMI(ctx, k8sclient, recreatedVMI.Name, namespace)

		By("Get VMI's pod")
		pod := getVMIPod(ctx, recreatedVMI)

		By("Try to evict the VMI pod; should fail, but trigger the VMI draining")
		evictNode(ctx, k8sClientSet, pod)

		By("wait for a VMI to be marked for deletion")
		waitForVMIDraining(ctx, k8sclient, vmiName, namespace)

		By("Verify the guest node was cordoned (drained) before VMI deletion")
		waitForNodeCordoned(ctx, clientSet, vmiName)

		By("remove the test finalizer")
		removeFinalizerFromVMI(ctx, k8sclient, recreatedVMI)

		By("wait for a new VMI to be created")
		getRecreatedVMI(ctx, k8sclient, vmiName, namespace, recreatedVMI.GetUID())

		By("Read the worker node from the tenant cluster, and validate its IP")
		validateNewNodeIP(ctx, k8sclient, clientSet, vmiName, namespace)
	})

	// This test will create a tenant cluster from `templates/cluster-template-ext-infra.yaml` template.
	// 1. generate secret in 'capk-system' namespace, containing external infra kubeconfig and namespace data
	// (note, the kubeconfig actually points to the same cluster, which is okay for the sake of the test)
	// 2. generate tenant cluster yaml manifests with `clusterctl generate cluster` command
	// 3. apply generated tenant cluster yaml manifests
	// 4. verify that tenant cluster machines booted and bootstrapped
	// 5. verify that tenant cluster control plane came up successfully
	It("should create a simple tenant cluster on external infrastructure", Label("externallyManaged"), func(ctx context.Context) {
		By("generating a secret with external infrastructure kubeconfig and namespace")
		createExternalInfraSecret(ctx)

		By("generating cluster manifests from example template")
		cmd := exec.Command(ClusterctlPath, "generate", "cluster", "kvcluster",
			"--from", "templates/cluster-template-ext-infra.yaml",
			"--kubernetes-version", os.Getenv("TENANT_CLUSTER_KUBERNETES_VERSION"),
			"--control-plane-machine-count=1",
			"--worker-machine-count=1",
			"--target-namespace", namespace)
		stdout, stderr := RunCmd(cmd)
		if len(stderr) > 0 {
			GinkgoLogr.Info("Warning", "clusterctl's stderr", string(stderr))
		}

		Expect(os.WriteFile(manifestsFile, stdout, 0644)).To(Succeed())

		By("applying cluster manifests")
		cmd = exec.Command(KubectlPath, "apply", "-f", manifestsFile)
		RunCmd(cmd)

		By("waiting for machines to be ready")
		waitForMachineReadiness(ctx, 2, 0)

		By("waiting for machines to bootstrap")
		waitForBootstrappedMachines(ctx)

		By("waiting for control plane")
		waitForControlPlane(ctx)
	})

	// The external remediation tests drive the MachineHealthCheck through a
	// node condition owned by the tests (see faultConditionType), so they
	// decide when a worker is unhealthy and when it has recovered.
	Context("with external remediation", Label("remediation"), func() {
		const (
			clusterName = "kvcluster"

			// bootWindow has to be short enough to let a test observe its
			// expiry, and long enough for a test to pause the cluster while
			// the retry is still pending.
			bootWindow = 2 * time.Minute
		)

		// A paused Cluster is never deleted: if a spec fails while its cluster
		// is paused, the cleanup of the enclosing container would time out and
		// leak the VMs into the following specs. This runs before it.
		AfterEach(func(ctx context.Context) {
			cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: clusterName}}
			patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"paused":false}}`))
			if err := k8sclient.Patch(ctx, cluster, patch); err != nil && !k8serrors.IsNotFound(err) {
				GinkgoLogr.Error(err, "failed to unpause the cluster")
			}
		})

		It("should restart an unhealthy node in place and hold back while the cluster is paused", Label("persistentVMs"), func(ctx context.Context) {
			createClusterFromTemplate("templates/cluster-template-persistent-storage.yaml")

			By("Waiting for control plane")
			waitForControlPlane(ctx)

			By("Waiting on kubevirt machines to bootstrap")
			waitForBootstrappedMachines(ctx)

			By("Waiting on kubevirt machines to be ready")
			waitForMachineReadiness(ctx, 2, 0)

			By("Waiting for getting access to the tenant cluster")
			tenant := waitForTenantAccess(ctx, 2)

			By("posting calico CNI manifests to the guest cluster and waiting for network")
			installCalicoCNI()

			By("Waiting for node readiness")
			waitForNodeReadiness(ctx)

			By("Selecting a worker node and recording what has to survive the restart")
			workerVMI := chooseWorkerVMI(ctx)
			machine := getMachineForVMI(ctx, workerVMI)
			identity := captureNodeIdentity(ctx, tenant, machine, workerVMI)
			bootID := getTenantNode(ctx, tenant, workerVMI.Name).Status.NodeInfo.BootID

			By("creating a MachineHealthCheck that remediates through a KubevirtRemediationTemplate")
			postRemediationTemplate(ctx, namespace, 2, int32(bootWindow.Seconds()))
			postRemediationMHC(ctx, namespace, clusterName)

			By("reporting a fault on the worker node")
			setNodeFault(ctx, tenant, workerVMI.Name, corev1.ConditionTrue)

			By("Waiting for the first restart to be issued")
			remediation := waitForRemediation(ctx, machine, 5*time.Minute, "first restart issued",
				func(r *infrav1.KubevirtRemediation) bool {
					return r.Status.RetryCount == 1 && r.Status.LastRemediated != nil
				})

			By("pausing the cluster while the retry is pending")
			setClusterPaused(ctx, namespace, clusterName, true)

			By("Waiting for the VMI to be recreated")
			restartedVMI := waitForRestartedVMI(ctx, namespace, workerVMI.Name, workerVMI.UID)

			By("Expecting no retry while paused, although the fault persists and the boot window expires")
			windowEnd := remediation.Status.LastRemediated.Add(bootWindow)
			Consistently(func(g Gomega) {
				// A single failed request must not fail the spec: only what
				// was actually read is asserted.
				vmi := &kubevirtv1.VirtualMachineInstance{}
				if err := k8sclient.Get(ctx, client.ObjectKeyFromObject(restartedVMI), vmi); err == nil || k8serrors.IsNotFound(err) {
					g.Expect(err).ToNot(HaveOccurred(), "the VMI was deleted while the cluster is paused")
					g.Expect(vmi.UID).To(Equal(restartedVMI.UID), "the VMI was restarted while the cluster is paused")
				}

				current, err := getRemediation(ctx, machine)
				if err != nil {
					return
				}
				g.Expect(current).ToNot(BeNil(), "the remediation request was removed while the cluster is paused")
				g.Expect(current.Status.RetryCount).To(Equal(int32(1)))
				g.Expect(current.Status.Phase).To(Equal(infrav1.PhaseWaiting))
			}).WithTimeout(max(time.Until(windowEnd), 0) + time.Minute).
				WithPolling(10 * time.Second).
				Should(Succeed())

			By("Waiting for the restarted node to become Ready")
			waitForNodeReadyAfter(ctx, tenant, workerVMI.Name, restartedVMI.CreationTimestamp)

			By("clearing the fault: the node recovered while the cluster was paused")
			setNodeFault(ctx, tenant, workerVMI.Name, corev1.ConditionFalse)

			// The MachineHealthCheck controller reconciles an object at most
			// once every 15 seconds, and needs two passes after the unpause:
			// one to lift its own pause, one to re-evaluate the Machine. The
			// node update above costs it a pass as well; let that one go by
			// now, so the verdict arrives some 15 seconds after the unpause
			// rather than 30, with the remediation controller holding back
			// for 60.
			time.Sleep(20 * time.Second)

			By("resuming the cluster")
			setClusterPaused(ctx, namespace, clusterName, false)

			By("Expecting the MachineHealthCheck to remove the remediation request")
			waitForRemoval(ctx, remediation, 600)

			By("Expecting the ExternallyRemediated condition to be removed from the Machine")
			Eventually(func(g Gomega) {
				current := &clusterv1.Machine{}
				g.Expect(k8sclient.Get(ctx, client.ObjectKeyFromObject(machine), current)).To(Succeed())
				g.Expect(conditions.Has(current, clusterv1.MachineExternallyRemediatedCondition)).To(BeFalse())
			}).WithTimeout(2 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())

			By("Expecting the recovered node not to be restarted again")
			Expect(getVmiByName(ctx, k8sclient, workerVMI.Name, namespace).UID).To(Equal(restartedVMI.UID))

			By("Expecting the node to be restarted in place: same Machine, VM, disks and Node")
			expectNodeIdentityPreserved(ctx, tenant, machine, restartedVMI, identity)
			waitForNodeReadyAfter(ctx, tenant, workerVMI.Name, restartedVMI.CreationTimestamp)
			Expect(getTenantNode(ctx, tenant, workerVMI.Name).Status.NodeInfo.BootID).ToNot(Equal(bootID), "the node did not reboot")
		})

		It("should replace the Machine once the restarts are exhausted, on external infrastructure", Label("persistentVMs", "externallyManaged"), func(ctx context.Context) {
			By("generating a secret with external infrastructure kubeconfig and namespace")
			createExternalInfraSecret(ctx)

			createClusterFromTemplate("templates/cluster-template-persistent-storage.yaml", useExternalInfra)

			By("Waiting for control plane")
			waitForControlPlane(ctx)

			By("Waiting on kubevirt machines to bootstrap")
			waitForBootstrappedMachines(ctx)

			By("Waiting on kubevirt machines to be ready")
			waitForMachineReadiness(ctx, 2, 0)

			By("Waiting for getting access to the tenant cluster")
			tenant := waitForTenantAccess(ctx, 2)

			workerVMI := chooseWorkerVMI(ctx)
			machine := getMachineForVMI(ctx, workerVMI)

			// The "external" infrastructure is this very cluster, so make sure
			// the VM really is reached through the kubeconfig of the secret.
			kubevirtMachine := &infrav1.KubevirtMachine{}
			Expect(k8sclient.Get(ctx, client.ObjectKeyFromObject(workerVMI), kubevirtMachine)).To(Succeed())
			Expect(kubevirtMachine.Spec.InfraClusterSecretRef).ToNot(BeNil())
			Expect(kubevirtMachine.Spec.InfraClusterSecretRef.Name).To(Equal(externalSecretName))

			By("creating a MachineHealthCheck that remediates through a KubevirtRemediationTemplate")
			postRemediationTemplate(ctx, namespace, 1, 60)
			postRemediationMHC(ctx, namespace, clusterName)

			By("reporting a fault that a restart does not fix")
			setNodeFault(ctx, tenant, workerVMI.Name, corev1.ConditionTrue)

			By("Expecting the remediation to give up after the only allowed restart")
			remediation, restarted := waitForExhaustedRemediation(ctx, machine, workerVMI)
			Expect(remediation.Status.RetryCount).To(Equal(int32(1)))
			Expect(restarted).To(BeTrue(), "the VMI was not restarted through the external infrastructure")

			By("Expecting the Machine to be replaced")
			waitForMachineReplacement(ctx, machine)

			By("Waiting on the new kubevirt machine to be ready")
			waitForMachineReadiness(ctx, 2, 0)
		})

		It("should replace a Machine without persistent storage right away", Label("ephemeralVMs"), func(ctx context.Context) {
			createClusterFromTemplate("templates/cluster-template.yaml")

			By("Waiting for control plane")
			waitForControlPlane(ctx)

			By("Waiting on kubevirt machines to bootstrap")
			waitForBootstrappedMachines(ctx)

			By("Waiting on kubevirt machines to be ready")
			waitForMachineReadiness(ctx, 2, 0)

			By("Waiting for getting access to the tenant cluster")
			tenant := waitForTenantAccess(ctx, 2)

			workerVMI := chooseWorkerVMI(ctx)
			machine := getMachineForVMI(ctx, workerVMI)

			By("creating a MachineHealthCheck that remediates through a KubevirtRemediationTemplate")
			postRemediationTemplate(ctx, namespace, 2, 60)
			postRemediationMHC(ctx, namespace, clusterName)

			By("reporting a fault on the worker node")
			setNodeFault(ctx, tenant, workerVMI.Name, corev1.ConditionTrue)

			By("Expecting the remediation to give up without restarting: the node boots from a containerDisk")
			remediation := waitForRemediation(ctx, machine, 5*time.Minute, "failed",
				func(r *infrav1.KubevirtRemediation) bool { return r.Status.Phase == infrav1.PhaseFailed })
			Expect(remediation.Status.RetryCount).To(BeZero())
			Expect(remediation.Status.LastRemediated).To(BeNil())

			By("Expecting the Machine to be replaced")
			waitForMachineReplacement(ctx, machine)

			By("Waiting on the new kubevirt machine to be ready")
			waitForMachineReadiness(ctx, 2, 0)
		})
	})
})

func waitForVMIDraining(ctx context.Context, k8sclient client.Client, vmiName, namespace string) {
	By("wait for VMI is marked for deletion")
	Eventually(func(g Gomega) {
		vmi := getVmiByName(ctx, k8sclient, vmiName, namespace)
		g.Expect(vmi).ShouldNot(BeNil())

		vmiDebugPrintout(vmi)

		g.Expect(vmi.Status.EvacuationNodeName).ShouldNot(BeEmpty())
		g.Expect(vmi.DeletionTimestamp).ShouldNot(BeNil())
	}).WithOffset(1).
		WithTimeout(time.Minute * 5).
		WithPolling(time.Second * 5).
		Should(Succeed())
}

func waitForNodeCordoned(ctx context.Context, cl *kubernetes.Clientset, nodeName string) {
	By("wait for guest node to be cordoned")
	Eventually(func(g Gomega) {
		node, err := cl.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(node.Spec.Unschedulable).To(BeTrueBecause("expected guest node %q to be cordoned (unschedulable)", nodeName))
	}).WithOffset(1).
		WithTimeout(time.Minute * 5).
		WithPolling(time.Second * 5).
		Should(Succeed())
}

func evictNode(ctx context.Context, cli *kubernetes.Clientset, pod *corev1.Pod) {
	err := cli.CoreV1().Pods(pod.Namespace).EvictV1beta1(ctx, &policy.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name: pod.Name,
		},
		DeleteOptions: &metav1.DeleteOptions{
			GracePeriodSeconds: ptr.To(int64(60 * 10)), // 10 minutes
		},
	})

	ExpectWithOffset(1, k8serrors.IsTooManyRequests(err)).To(BeTrue(), "should return TooManyRequests error; got %v instead", err)
}

func getRecreatedVMI(ctx context.Context, k8sclient client.Client, vmiName string, namespace string, originalUID types.UID) *kubevirtv1.VirtualMachineInstance {
	var vmi *kubevirtv1.VirtualMachineInstance

	Eventually(func(g Gomega) types.UID {
		vmi = getVmiByName(ctx, k8sclient, vmiName, namespace)
		g.Expect(vmi).ShouldNot(BeNil())

		vmiDebugPrintout(vmi)

		g.Expect(vmi.Status.EvacuationNodeName).Should(BeEmpty())
		g.Expect(vmi.DeletionTimestamp).Should(BeNil())

		return vmi.GetUID()
	}).WithOffset(1).
		WithTimeout(time.Minute * 8).
		WithPolling(time.Second * 5).
		ShouldNot(Equal(originalUID)) // make sure that a new VMI was created

	return vmi
}

func validateNewNodeIP(ctx context.Context, k8sclient client.Client, cl *kubernetes.Clientset, vmiName, namespace string) {
	Eventually(func(g Gomega) bool {
		// reading the node and the VMI again and again, because it takes time to the IPs to be synchronized
		node, err := cl.CoreV1().Nodes().Get(ctx, vmiName, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())

		var nodeIp string
		for _, address := range node.Status.Addresses {
			if address.Type == "InternalIP" {
				nodeIp = address.Address
			}
		}

		g.Expect(nodeIp).ShouldNot(BeEmpty(), "node's IP is not set")

		vmi := getVmiByName(ctx, k8sclient, vmiName, namespace)
		g.Expect(vmi).ShouldNot(BeNil())

		for _, ifs := range vmi.Status.Interfaces {
			for _, ip := range ifs.IPs {
				if ip == nodeIp {
					return true
				}
			}
		}
		return false

	}).WithTimeout(5 * time.Minute).
		WithOffset(1).
		WithPolling(10 * time.Second).
		Should(BeTrue())
}

func vmiDebugPrintout(vmi *kubevirtv1.VirtualMachineInstance) {
	GinkgoWriter.Printf(`[Debug] VMI: {"UID": "%v", "DeletionTimestamp": "%v", "EvacuationNodeName": "%s"}`+"\n",
		vmi.UID, vmi.DeletionTimestamp, vmi.Status.EvacuationNodeName)
}

func addFinalizerFromVMI(ctx context.Context, k8sclient client.Client, vmiName, namespace string) *kubevirtv1.VirtualMachineInstance {

	patchBytes := []byte(fmt.Sprintf(`[{"op": "add", "path": "/metadata/finalizers/-", "value": "%s"}]`, testFinalizer))
	patch := client.RawPatch(types.JSONPatchType, patchBytes)

	Eventually(func(g Gomega) error {
		vmi := getVmiByName(ctx, k8sclient, vmiName, namespace)
		g.Expect(vmi).ToNot(BeNil())
		return k8sclient.Patch(ctx, vmi, patch)
	}).WithOffset(1).
		WithTimeout(time.Minute).
		WithPolling(2 * time.Second).
		Should(Succeed())

	vmi := getVmiByName(ctx, k8sclient, vmiName, namespace)
	return vmi
}

func removeFinalizerFromVMI(ctx context.Context, k8sclient client.Client, vmi *kubevirtv1.VirtualMachineInstance) {
	vmi = getVmiByKey(ctx, k8sclient, client.ObjectKeyFromObject(vmi))

	index := -1
	for i, finalizer := range vmi.Finalizers {
		if finalizer == testFinalizer {
			index = i
			break
		}
	}
	ExpectWithOffset(1, index).To(BeNumerically(">=", 0))

	patchBytes := []byte(fmt.Sprintf(`[{"op": "remove", "path": "/metadata/finalizers/%d"}]`, index))
	patch := client.RawPatch(types.JSONPatchType, patchBytes)

	Eventually(func(g Gomega) error {
		return k8sclient.Patch(ctx, vmi, patch)
	}).WithOffset(1).
		WithTimeout(time.Minute).
		WithPolling(2 * time.Second).
		Should(Succeed())
}

func getVmiByName(ctx context.Context, cli client.Client, name, namespace string) *kubevirtv1.VirtualMachineInstance {
	key := client.ObjectKey{Namespace: namespace, Name: name}
	return getVmiByKey(ctx, cli, key)
}

func getVmiByKey(ctx context.Context, cli client.Client, key client.ObjectKey) *kubevirtv1.VirtualMachineInstance {
	vmi := &kubevirtv1.VirtualMachineInstance{}
	Expect(cli.Get(ctx, key, vmi)).To(Succeed())
	return vmi
}

func printObjFunc(obj any) func() string {
	return func() string {
		sb := &strings.Builder{}
		sb.WriteString("the object json is:\n")
		enc := json.NewEncoder(sb)
		enc.SetIndent("", "  ")
		err := enc.Encode(obj)
		if err != nil {
			return "got error when trying to marshal the object; " + err.Error()
		}

		sb.Write([]byte{'\n'})
		return sb.String()
	}
}
