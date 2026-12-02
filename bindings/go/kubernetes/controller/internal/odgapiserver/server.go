package odgapiserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	apiopenapi "k8s.io/apiserver/pkg/endpoints/openapi"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	"k8s.io/apiserver/pkg/util/compatibility"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1/openapi"
)

const (
	// Name is the name of the server, in its logs and in what it tells its clients.
	Name = "odg-apiserver"

	// DefaultUpstreamTimeout is how long one request to the Open Delivery Gear service
	// may take unless [Options.UpstreamTimeout] says otherwise. A get of a resource
	// report is two requests, and the generic API server ends a request after a minute.
	DefaultUpstreamTimeout = 20 * time.Second

	// openAPITitle is the title of the OpenAPI documents the server publishes.
	openAPITitle = "Open Delivery Gear"

	// clusterUIDTimeout bounds the one read of the kube-system namespace at start.
	clusterUIDTimeout = 15 * time.Second
)

// Options configures the aggregated API server.
type Options struct {
	// Client is the client of the /api/v2 contract everything served is read with.
	// Required. It presents the identity of this server to the service.
	Client odgv2.ClientWithResponsesInterface
	// ClusterID is the name of the cluster the server runs in, as the controller that
	// mirrors ScanPolicy objects is configured with: the reports of namespace N are
	// those of the tenant "<ClusterID>/N". Required.
	ClusterID string
	// ClusterUID tells this cluster from another one that is configured with the same
	// ClusterID: the UID of its kube-system namespace, which the controller puts with
	// the origin of every policy it mirrors. A report of a policy whose origin carries
	// another UID is never shown; one whose origin carries none is.
	//
	// When it is empty, New reads it from the cluster once ([ClusterUID]): with
	// KubeClient when that is set, else, unless the delegation is replaced
	// (Authenticator, Authorizer), with the configuration the server asks the
	// kube-apiserver with. New fails when it cannot be read: the identity of the
	// server needs "get" on the namespace kube-system. Only a server with the
	// delegation replaced and no KubeClient (tests) runs without it.
	ClusterUID string
	// UpstreamTimeout bounds one request to the service. Default:
	// [DefaultUpstreamTimeout].
	UpstreamTimeout time.Duration

	// BindAddress is the address the API is served on over HTTPS, as "host:port" or
	// ":port"; the host is an IP address.
	BindAddress string
	// CertFile and KeyFile name the key pair the API is served with. With both empty
	// the server makes itself a self-signed certificate that it keeps in memory.
	CertFile, KeyFile string
	// Listener is served on instead of BindAddress when set (tests: a listener on
	// port 0, which BindAddress cannot ask for). The server takes it over.
	Listener net.Listener

	// KubeClient is optional. When set, an informer factory on it is handed to the
	// generic server; nothing in this server asks it for an informer. The UID of the
	// cluster is read with it (see ClusterUID).
	KubeClient kubernetes.Interface

	// Authenticator and Authorizer replace the delegation to the kube-apiserver
	// (tests only). They replace it as a whole: also the anonymous access to the
	// health endpoints is theirs to grant.
	Authenticator authenticator.Request
	Authorizer    authorizer.Authorizer
	// AuthKubeconfig is the kubeconfig the server asks the kube-apiserver with (token
	// and subject access reviews, the extension-apiserver-authentication ConfigMap).
	// Empty: the configuration of the pod the server runs in.
	AuthKubeconfig string
}

// New builds the server. The caller runs it with PrepareRun().RunWithContext(ctx).
//
// The address is taken when the server is built, not when it runs; a server that cannot
// be built gives it back.
//
// Unless Authenticator and Authorizer are set, authentication and authorization are
// delegated to the kube-apiserver. That needs the kube-apiserver at start: New fails
// when the ConfigMap extension-apiserver-authentication in kube-system cannot be read,
// or the UID of that namespace ([Options.ClusterUID]), and the process is expected to
// end and to be started again.
func New(o Options) (_ *genericapiserver.GenericAPIServer, err error) {
	if err := validate(o); err != nil {
		return nil, err
	}

	cfg := genericapiserver.NewConfig(Codecs)
	cfg.EffectiveVersion = compatibility.DefaultBuildEffectiveVersion()
	// The default serves /debug/pprof on the API port; this port serves the API only.
	cfg.EnableProfiling = false

	namer := apiopenapi.NewDefinitionNamer(openAPIScheme)
	cfg.OpenAPIConfig = genericapiserver.DefaultOpenAPIConfig(openapi.GetOpenAPIDefinitions, namer)
	cfg.OpenAPIConfig.Info.Title = openAPITitle
	cfg.OpenAPIConfig.Info.Version = scanv1alpha1.Version
	// Without the OpenAPI v3 configuration the API group cannot be installed.
	cfg.OpenAPIV3Config = genericapiserver.DefaultOpenAPIV3Config(openapi.GetOpenAPIDefinitions, namer)
	cfg.OpenAPIV3Config.Info.Title = openAPITitle
	cfg.OpenAPIV3Config.Info.Version = scanv1alpha1.Version

	serving, err := servingOptions(o)
	if err != nil {
		return nil, err
	}
	// The authentication options below read the serving configuration: this comes first.
	if err := serving.WithLoopback().ApplyTo(&cfg.SecureServing, &cfg.LoopbackClientConfig); err != nil {
		return nil, fmt.Errorf("secure serving: %w", err)
	}
	defer func() {
		if err != nil {
			_ = cfg.SecureServing.Listener.Close()
		}
	}()

	if o.Authenticator != nil {
		cfg.Authentication.Authenticator = o.Authenticator
	} else {
		authentication := genericoptions.NewDelegatingAuthenticationOptions()
		authentication.RemoteKubeConfigFile = o.AuthKubeconfig
		if err := authentication.ApplyTo(&cfg.Authentication, cfg.SecureServing, cfg.OpenAPIConfig); err != nil {
			return nil, fmt.Errorf("delegated authentication: %w", err)
		}
	}
	if o.Authorizer != nil {
		cfg.Authorization.Authorizer = o.Authorizer
	} else {
		authorization := genericoptions.NewDelegatingAuthorizationOptions()
		authorization.RemoteKubeConfigFile = o.AuthKubeconfig
		if err := authorization.ApplyTo(&cfg.Authorization); err != nil {
			return nil, fmt.Errorf("delegated authorization: %w", err)
		}
	}

	// After the delegation: a server that cannot reach its kube-apiserver says so in
	// the terms of the delegation.
	if o.ClusterUID, err = clusterUID(o); err != nil {
		return nil, err
	}
	storage, err := newStorage(o)
	if err != nil {
		return nil, err
	}

	// Without a factory the hook that starts informers and the readiness check that
	// waits for them are not installed.
	var factory informers.SharedInformerFactory
	if o.KubeClient != nil {
		factory = informers.NewSharedInformerFactory(o.KubeClient, 0)
	}
	server, err := cfg.Complete(factory).New(Name, genericapiserver.NewEmptyDelegate())
	if err != nil {
		return nil, fmt.Errorf("generic api server: %w", err)
	}

	group := genericapiserver.NewDefaultAPIGroupInfo(scanv1alpha1.GroupName, Scheme, metav1.ParameterCodec, Codecs)
	group.VersionedResourcesStorageMap[scanv1alpha1.Version] = storage
	if err := server.InstallAPIGroup(&group); err != nil {
		return nil, fmt.Errorf("install api group %s: %w", scanv1alpha1.GroupName, err)
	}
	return server, nil
}

// validate checks what the storage needs, before anything is taken or asked.
func validate(o Options) error {
	switch {
	case o.Client == nil:
		return errors.New("the client of the Open Delivery Gear service is required")
	case o.ClusterID == "":
		return errors.New("the cluster id is required")
	}
	return nil
}

// newStorage returns the storage of every resource of the group.
func newStorage(o Options) (map[string]rest.Storage, error) {
	if err := validate(o); err != nil {
		return nil, err
	}
	service := upstream{client: o.Client, timeout: o.UpstreamTimeout}
	if service.timeout <= 0 {
		service.timeout = DefaultUpstreamTimeout
	}
	return map[string]rest.Storage{
		scanv1alpha1.ResourceReports: NewStorage(&resourceReports{upstream: service, clusterID: o.ClusterID, clusterUID: o.ClusterUID}),
		scanv1alpha1.ScanTasks:       NewStorage(&scanTasks{upstream: service}),
		scanv1alpha1.Scanners:        NewStorage(&scanners{upstream: service}),
		scanv1alpha1.Operations:      NewStorage(&operations{upstream: service}),
	}, nil
}

// ClusterUID returns what tells a cluster from every other one, whatever cluster id it
// is configured with: the UID of its kube-system namespace. It is the value the
// controller that mirrors ScanPolicy objects puts as origin.cluster_uid.
func ClusterUID(ctx context.Context, kube kubernetes.Interface) (string, error) {
	namespace, err := kube.CoreV1().Namespaces().Get(ctx, metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read the UID of namespace %s (the server needs \"get\" on that namespace): %w", metav1.NamespaceSystem, err)
	}
	if namespace.GetUID() == "" {
		return "", fmt.Errorf("namespace %s has no UID", metav1.NamespaceSystem)
	}
	return string(namespace.GetUID()), nil
}

// clusterUID returns the UID of the cluster the server runs in, as [Options.ClusterUID]
// says where it comes from.
func clusterUID(o Options) (string, error) {
	kube := o.KubeClient
	switch {
	case o.ClusterUID != "":
		return o.ClusterUID, nil
	case kube != nil:
	case o.Authenticator != nil && o.Authorizer != nil:
		// No cluster is asked anything.
		return "", nil
	default:
		// As the delegation: the named kubeconfig, or the configuration of the pod.
		cfg, err := clientcmd.BuildConfigFromFlags("", o.AuthKubeconfig)
		if err != nil {
			return "", fmt.Errorf("cluster uid: %w", err)
		}
		if kube, err = kubernetes.NewForConfig(cfg); err != nil {
			return "", fmt.Errorf("cluster uid: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), clusterUIDTimeout)
	defer cancel()
	uid, err := ClusterUID(ctx, kube)
	if err != nil {
		return "", fmt.Errorf("cluster uid: %w", err)
	}
	return uid, nil
}

// servingOptions returns how the API is served: on the listener or the address of the
// options, with their key pair or a self-signed certificate.
func servingOptions(o Options) (*genericoptions.SecureServingOptions, error) {
	serving := genericoptions.NewSecureServingOptions()
	if o.Listener != nil {
		serving.Listener = o.Listener
	} else {
		host, portString, err := net.SplitHostPort(o.BindAddress)
		if err != nil {
			return nil, fmt.Errorf("invalid bind address %q: %w", o.BindAddress, err)
		}
		port, err := strconv.Atoi(portString)
		if err != nil || port <= 0 {
			return nil, fmt.Errorf("invalid bind address %q: a port above 0 is required", o.BindAddress)
		}
		if host != "" {
			if serving.BindAddress = net.ParseIP(host); serving.BindAddress == nil {
				return nil, fmt.Errorf("invalid bind address %q: the host must be an IP address", o.BindAddress)
			}
		}
		serving.BindPort = port
	}
	serving.ServerCert.CertKey.CertFile = o.CertFile
	serving.ServerCert.CertKey.KeyFile = o.KeyFile
	// Without a certificate directory a missing key pair is generated in memory and
	// nothing is written.
	serving.ServerCert.CertDirectory = ""
	if err := serving.MaybeDefaultWithSelfSignedCerts("localhost", nil, []net.IP{net.ParseIP("127.0.0.1")}); err != nil {
		return nil, fmt.Errorf("self-signed serving certificate: %w", err)
	}
	return serving, nil
}
