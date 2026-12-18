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
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigwv1beta1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	egv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

var (
	ctx           context.Context
	cancelMgr     context.CancelFunc
	mgrDone       chan struct{}
	testEnv       *envtest.Environment
	cfg           *rest.Config
	k8sClient     client.Client
	testMgr       ctrl.Manager
	testScheme    *runtime.Scheme
	testNamespace = "default"
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	ctx, cancelMgr = context.WithCancel(context.Background())

	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			filepath.Join("..", "..", "testdata", "lws-crd"),
			filepath.Join("..", "..", "testdata", "gateway-crds"),
			filepath.Join("..", "..", "testdata", "servicemonitor-crd"),
			filepath.Join("..", "..", "testdata", "aigateway-crds"),
			filepath.Join("..", "..", "testdata", "envoy-gateway-crds"),
			filepath.Join("..", "..", "testdata", "cdi-crds"),
			filepath.Join("..", "..", "testdata", "kubevirt-crds"),
		},
	}
	// kube-apiserver 1.36 takes ~60s to exit on SIGTERM while informer
	// watches are active; raise envtest's default 20s stop timeout so
	// AfterSuite teardown succeeds.
	testEnv.ControlPlaneStopTimeout = 120 * time.Second

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())

	testScheme = runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(testScheme))
	utilruntime.Must(aiv1alpha1.AddToScheme(testScheme))
	utilruntime.Must(ipamv1alpha1.AddToScheme(testScheme))
	utilruntime.Must(leaderworkersetv1.AddToScheme(testScheme))
	utilruntime.Must(gatewayv1.Install(testScheme))
	utilruntime.Must(monitoringv1.AddToScheme(testScheme))
	utilruntime.Must(aigwv1beta1.AddToScheme(testScheme))
	utilruntime.Must(egv1alpha1.AddToScheme(testScheme))

	k8sClient, err = client.New(cfg, client.Options{Scheme: testScheme})
	Expect(err).NotTo(HaveOccurred())

	// Every conformant cluster carries this Service, and envtest is the one
	// cluster that does not: it starts an apiserver with no kube-controller-manager
	// to create it. The DevEnvironment reconciler reads it for the activity
	// agent's egress allowance (::apiserverEgress) and fails the reconcile when
	// it is missing, so creating it here is what makes envtest look like the
	// cluster the controller is written for. Without it every idle-enabled
	// environment in this suite fails to reconcile.
	//
	// No ClusterIP is named: the address is the cluster's to choose, and the
	// controller is asserted against whatever this apiserver allocates.
	apiserverService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: kubernetesServiceName, Namespace: metav1.NamespaceDefault},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "https", Port: 443, Protocol: corev1.ProtocolTCP}},
		},
	}
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, apiserverService))).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(apiserverService), apiserverService)).To(Succeed())
	Expect(apiserverService.Spec.ClusterIP).NotTo(BeEmpty())

	// The VM environment fixtures: a storage class the system disk can be
	// cloned onto, and a KubeVirt install new enough for the platform preflight.
	// Neither exists in a bare envtest cluster, and without them every
	// environment would stop at PlatformNotReady before anything under test ran.
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: testVMDiskStorageClass},
		Provisioner: "kubernetes.io/no-provisioner",
	}))).To(Succeed())

	// The KubeVirt CR lives in KubeVirt's own namespace, which envtest does not
	// create.
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: testKubeVirtNamespace},
	}))).To(Succeed())

	kubeVirt := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "KubeVirt",
		"metadata":   map[string]any{nameField: testKubeVirtName, namespaceField: testKubeVirtNamespace},
	}}
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, kubeVirt))).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testKubeVirtNamespace, Name: testKubeVirtName}, kubeVirt)).To(Succeed())
	kubeVirt.Object[statusField] = map[string]any{observedKubeVirtVersionField: testKubeVirtVersion}
	Expect(k8sClient.Status().Update(ctx, kubeVirt)).To(Succeed())

	// The VM test Gateway's dataplane Service. Envoy Gateway would own it in a
	// real cluster; envtest runs no gateway, and the controller reads it to map
	// each listener to its external port. A LoadBalancer dataplane serves each
	// listener on the listener's own port, which keeps the VM endpoints at the
	// listener port the specs expect. It mirrors every port in the L4 pool on
	// both protocols, as the gateway programs a Service port per listener.
	dataplanePorts := []corev1.ServicePort{{Name: DefaultEndpointPortName, Port: 80, Protocol: corev1.ProtocolTCP}}
	for port := int32(testL4PortRangeStart); port <= 20100; port++ {
		dataplanePorts = append(dataplanePorts,
			corev1.ServicePort{Name: fmt.Sprintf("tcp-%d", port), Port: port, Protocol: corev1.ProtocolTCP},
			corev1.ServicePort{Name: fmt.Sprintf("udp-%d", port), Port: port, Protocol: corev1.ProtocolUDP},
		)
	}
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: testGatewayDataplaneNamespace},
	}))).To(Succeed())
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vm-test-gateway-dataplane",
			Namespace: testGatewayDataplaneNamespace,
			Labels: map[string]string{
				gatewayDataplaneNameLabel:      vmTestGatewayName,
				gatewayDataplaneNamespaceLabel: testNamespace,
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer,
			// Do not let the apiserver auto-allocate a nodePort for this
			// Service: the DevEnvironment specs allocate fixed nodePorts from
			// 31000 upward and an auto-assigned one can collide with them.
			AllocateLoadBalancerNodePorts: ptr(false),
			Ports:                         dataplanePorts,
		},
	}))).To(Succeed())

	// The console proxy Deployment the VMEnvironment controller checks before it
	// reports RouteReady=True. envtest runs no deployment controller, so the spec
	// writes the status the controller reads. It lives in the test namespace,
	// which is also where the suite points the console HTTPRoutes.
	proxy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: defaultVMConsoleProxyName, Namespace: testNamespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{testForeignLabelKey: "vm-console-proxy"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testForeignLabelKey: "vm-console-proxy"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "proxy", Image: "busybox"}}},
			},
		},
	}
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, proxy))).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), proxy)).To(Succeed())
	proxy.Status.Replicas = 1
	proxy.Status.ReadyReplicas = 1
	proxy.Status.AvailableReplicas = 1
	proxy.Status.Conditions = []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue,
	}}
	Expect(k8sClient.Status().Update(ctx, proxy)).To(Succeed())

	testMgr, err = ctrl.NewManager(cfg, ctrl.Options{
		Scheme: testScheme,
		// Disable the metrics server: its default bind address (:8080) is
		// often occupied on dev machines, and a bind failure aborts manager
		// startup before any controller runs.
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())

	err = (&ModelVersionReconciler{Client: testMgr.GetClient(), Scheme: testMgr.GetScheme()}).SetupWithManager(testMgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&InferenceRuntimeProfileReconciler{Client: testMgr.GetClient(), Scheme: testMgr.GetScheme()}).SetupWithManager(testMgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&InferenceServiceReconciler{Client: testMgr.GetClient(), Scheme: testMgr.GetScheme()}).SetupWithManager(testMgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&DevEnvironmentReconciler{
		Client: testMgr.GetClient(),
		Scheme: testMgr.GetScheme(),
		Config: DevEnvironmentControllerConfig{
			GatewayName:               testDevEnvGatewayName,
			GatewayNamespace:          testNamespace,
			GatewayDataplaneNamespace: testGatewayDataplaneNamespace,
			HTTPPort:                  80,
			L4PortRangeStart:          testL4PortRangeStart,
			L4PortRangeEnd:            20100,
			// Not the production defaults, so a spec can tell a resource name
			// that reached the pod from the flag through the config apart from
			// one the controller defaulted on its own.
			RDMAIBResource:   testRDMAIBResource,
			RDMARoCEResource: testRDMARoCEResource,
		},
	}).SetupWithManager(testMgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&VMImageReconciler{Client: testMgr.GetClient(), Scheme: testMgr.GetScheme()}).SetupWithManager(testMgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&VMEnvironmentReconciler{
		Client: testMgr.GetClient(),
		Scheme: testMgr.GetScheme(),
		// envtest serves no guest and no DNS for one; the specs that care about
		// the channel replace this probe themselves.
		SSHProbe: func(context.Context, string) error { return nil },
		Config: VMEnvironmentControllerConfig{
			GatewayName:               vmTestGatewayName,
			GatewayNamespace:          testNamespace,
			GatewayDataplaneNamespace: testGatewayDataplaneNamespace,
			L4PortRangeStart:          testL4PortRangeStart,
			L4PortRangeEnd:            20100,
			// Not the production names, so a rendered object can be told from
			// one the controller defaulted on its own.
			DiskStorageClass:       testVMDiskStorageClass,
			StopGrace:              testVMStopGrace,
			BootTimeout:            time.Hour,
			DNSServers:             []string{testVMDNSServer},
			NTPServers:             []string{testVMNTPServer},
			ClusterCIDRs:           []string{testVMServiceCIDR, testVMPodCIDR},
			DNSServersConfigured:   true,
			NTPServersConfigured:   true,
			ClusterCIDRsConfigured: true,
			KubeVirtNamespace:      testKubeVirtNamespace,
			KubeVirtName:           testKubeVirtName,
			HTTPPort:               80,
			ConsoleProxyNamespace:  testNamespace,
		},
	}).SetupWithManager(testMgr)
	Expect(err).NotTo(HaveOccurred())

	mgrDone = make(chan struct{})
	go func() {
		defer close(mgrDone)
		defer GinkgoRecover()
		Expect(testMgr.Start(ctx)).To(Succeed())
	}()
})

var _ = AfterSuite(func() {
	// Stop the manager first so its informer watches are closed before the
	// control plane is torn down; kube-apiserver exits promptly once no
	// watches remain.
	cancelMgr()
	<-mgrDone
	Expect(testEnv.Stop()).To(Succeed())
})
