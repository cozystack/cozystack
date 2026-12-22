/*
Copyright 2024 The Cozystack Authors.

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

package apiserver

import (
	"context"
	"fmt"
	"time"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsvalidation "github.com/cozystack/cozystack/pkg/apis/apps/validation"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/cozystack/cozystack/pkg/apis/apps"
	appsinstall "github.com/cozystack/cozystack/pkg/apis/apps/install"
	"github.com/cozystack/cozystack/pkg/apis/core"
	coreinstall "github.com/cozystack/cozystack/pkg/apis/core/install"
	"github.com/cozystack/cozystack/pkg/apis/sdn"
	sdninstall "github.com/cozystack/cozystack/pkg/apis/sdn/install"
	"github.com/cozystack/cozystack/pkg/config"
	cozyregistry "github.com/cozystack/cozystack/pkg/registry"
	applicationstorage "github.com/cozystack/cozystack/pkg/registry/apps/application"
	credentialstorage "github.com/cozystack/cozystack/pkg/registry/core/credential"
	optionstorage "github.com/cozystack/cozystack/pkg/registry/core/option"
	tapstorage "github.com/cozystack/cozystack/pkg/registry/core/tap"
	tenantstorage "github.com/cozystack/cozystack/pkg/registry/core/tenant"
	tenantmodulestorage "github.com/cozystack/cozystack/pkg/registry/core/tenantmodule"
	tenantnamespacestorage "github.com/cozystack/cozystack/pkg/registry/core/tenantnamespace"
	tenantsecretstorage "github.com/cozystack/cozystack/pkg/registry/core/tenantsecret"
	securitygroupstorage "github.com/cozystack/cozystack/pkg/registry/sdn/securitygroup"
)

var (
	// Scheme defines methods for serializing and deserializing API objects.
	Scheme    = runtime.NewScheme()
	mgrScheme = runtime.NewScheme()
	// Codecs provides methods for retrieving codecs and serializers for specific
	// versions and content types.
	Codecs            = serializer.NewCodecFactory(Scheme)
	CozyComponentName = "cozy"
	syncPeriod        = 5 * time.Minute
)

func init() {
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zap.Options{
		Development: true,
		// any other zap.Options tweaks
	})))
	klog.SetLogger(ctrl.Log.WithName("klog"))
	appsinstall.Install(Scheme)
	coreinstall.Install(Scheme)
	sdninstall.Install(Scheme)

	// Register HelmRelease types.
	if err := helmv2.AddToScheme(mgrScheme); err != nil {
		panic(fmt.Errorf("failed to add HelmRelease types to scheme: %w", err))
	}

	// Register the in-tree CiliumNetworkPolicy mirror backing SecurityGroup.
	if err := securitygroupstorage.AddToScheme(mgrScheme); err != nil {
		panic(fmt.Errorf("failed to add CiliumNetworkPolicy mirror to scheme: %w", err))
	}

	if err := corev1.AddToScheme(mgrScheme); err != nil {
		panic(fmt.Errorf("failed to add core types to scheme: %w", err))
	}
	if err := rbacv1.AddToScheme(mgrScheme); err != nil {
		panic(fmt.Errorf("failed to add RBAC types to scheme: %w", err))
	}

	// Register Cozystack types for WorkloadMonitor queries.
	if err := cozyv1alpha1.AddToScheme(mgrScheme); err != nil {
		panic(fmt.Errorf("failed to add Cozystack types to scheme: %w", err))
	}
	// Tenants are stored as TenantClaims and resolved through TenantAllocations.
	if err := internalv1alpha1.AddToScheme(mgrScheme); err != nil {
		panic(fmt.Errorf("failed to add internal types to scheme: %w", err))
	}
	// Add unversioned types.
	metav1.AddToGroupVersion(Scheme, schema.GroupVersion{Version: "v1"})

	// Add unversioned types.
	unversioned := schema.GroupVersion{Group: "", Version: "v1"}
	Scheme.AddUnversionedTypes(unversioned,
		&metav1.Status{},
		&metav1.APIVersions{},
		&metav1.APIGroupList{},
		&metav1.APIGroup{},
		&metav1.APIResourceList{},
	)
}

// Config defines the configuration for the apiserver.
type Config struct {
	GenericConfig  *genericapiserver.RecommendedConfig
	ResourceConfig *config.ResourceConfig
	ServeSDN       bool
	// CredentialsCOSIWait bounds the wait of a mint or a revoke on an
	// engine-issued credential; zero keeps the default.
	CredentialsCOSIWait time.Duration
}

// CozyServer holds the state for the Kubernetes master/api server.
type CozyServer struct {
	GenericAPIServer *genericapiserver.GenericAPIServer
}

type completedConfig struct {
	GenericConfig       genericapiserver.CompletedConfig
	ResourceConfig      *config.ResourceConfig
	ServeSDN            bool
	CredentialsCOSIWait time.Duration
}

// CompletedConfig embeds a private pointer that cannot be created outside of this package.
type CompletedConfig struct {
	*completedConfig
}

// Complete fills in any fields that are not set but are required for valid operation.
func (cfg *Config) Complete() CompletedConfig {
	c := completedConfig{
		cfg.GenericConfig.Complete(),
		cfg.ResourceConfig,
		cfg.ServeSDN,
		cfg.CredentialsCOSIWait,
	}

	return CompletedConfig{&c}
}

func runDNSVisibilityMigration(ctx context.Context, watchCli client.WithWatch) error {
	err := securitygroupstorage.MigrateDNSVisibility(ctx, watchCli)
	// SecurityGroup operations already fail loudly without Cilium. A missing
	// backend must not prevent unrelated aggregated API groups from starting.
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		klog.Warningf("Skipping SecurityGroup DNS visibility migration because CiliumNetworkPolicy is unavailable: %v", err)
		return nil
	}
	return err
}

// New returns a new instance of CozyServer from the given configuration.
func (c completedConfig) New() (*CozyServer, error) {
	genericServer, err := c.GenericConfig.New("cozy-apiserver", genericapiserver.NewEmptyDelegate())
	if err != nil {
		return nil, err
	}

	s := &CozyServer{
		GenericAPIServer: genericServer,
	}

	// Create a dynamic client for HelmRelease using InClusterConfig.
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeconfig: %w", err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: mgrScheme,
		Cache:  cache.Options{SyncPeriod: &syncPeriod},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to build manager: %w", err)
	}

	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&corev1.Service{},
		"spec.type",
		func(rawObj client.Object) []string {
			svc := rawObj.(*corev1.Service)
			return []string{string(svc.Spec.Type)}
		}); err != nil {
		return nil, fmt.Errorf("failed to index service spec.type field: %w", err)
	}

	ctx := ctrl.SetupSignalHandler()

	if err = mustGetInformers(ctx, mgr,
		&helmv2.HelmRelease{},
		&corev1.Secret{},
		&corev1.Namespace{},
		&corev1.Service{},
		&rbacv1.RoleBinding{},
		&cozyv1alpha1.WorkloadMonitor{},
		&internalv1alpha1.TenantClaim{},
		&internalv1alpha1.TenantAllocation{},
	); err != nil {
		return nil, fmt.Errorf("failed to get informers: %w", err)
	}

	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic(fmt.Errorf("manager start failed: %w", err))
		}
	}()

	if ok := mgr.GetCache().WaitForCacheSync(ctx); !ok {
		return nil, fmt.Errorf("cache sync failed")
	}

	// The create path reads installation defaults from this cache. The API waits
	// for the first sync so a create does not race it, but only for a bounded
	// time: the defaults are optional and an unreadable ConfigMap must not keep
	// the whole API from serving.
	defaultsCache, err := applicationstorage.NewInstallationDefaultsCache(cfg, mgrScheme)
	if err != nil {
		return nil, fmt.Errorf("failed to build application defaults cache: %w", err)
	}
	if _, err := defaultsCache.GetInformer(ctx, &corev1.ConfigMap{}); err != nil {
		return nil, fmt.Errorf("failed to get application defaults informer: %w", err)
	}
	go func() {
		if err := defaultsCache.Start(ctx); err != nil {
			panic(fmt.Errorf("application defaults cache start failed: %w", err))
		}
	}()
	syncCtx, cancelSync := context.WithTimeout(ctx, applicationstorage.InstallationDefaultsSyncTimeout)
	defer cancelSync()
	if ok := defaultsCache.WaitForCacheSync(syncCtx); !ok {
		klog.Warning("Application defaults cache did not sync; creates skip installation defaults until it does")
	}

	cli := mgr.GetClient()
	watchCli, err := client.NewWithWatch(cfg, client.Options{Scheme: mgrScheme})
	if err != nil {
		return nil, fmt.Errorf("failed to build watch client: %w", err)
	}
	if c.ServeSDN {
		// Writes project the helper for new and updated SecurityGroups. Upgrade
		// policies already stored before serving reads, or existing FQDN rules
		// would remain without DNS discovery until every tenant re-saved them.
		if err := runDNSVisibilityMigration(ctx, watchCli); err != nil {
			return nil, fmt.Errorf("failed to migrate SecurityGroup DNS visibility: %w", err)
		}
	}
	// Dynamic client for the Option resource's providers — direct (uncached)
	// reads of arbitrary kinds (Nodes, KubeVirt, instancetypes, …) without
	// registering an informer for each.
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build dynamic client: %w", err)
	}
	// --- dynamically-configured, per-tenant resources ---
	appsV1alpha1Storage := map[string]rest.Storage{}
	modulesByKind := map[string]applicationstorage.TenantModuleSource{}
	var tenantStorage *applicationstorage.REST
	for _, resConfig := range c.ResourceConfig.Resources {
		storage := applicationstorage.NewREST(cli, watchCli, defaultsCache, &resConfig)
		appsV1alpha1Storage[resConfig.Application.Plural] = cozyregistry.RESTInPeace(storage)
		modulesByKind[resConfig.Application.Kind] = applicationstorage.TenantModuleSource{Plural: resConfig.Application.Plural, OpenAPISchema: resConfig.Application.OpenAPISchema}
		if resConfig.Application.Kind == appsvalidation.TenantKind {
			tenantStorage = storage
		}
	}
	if tenantStorage != nil {
		tenantStorage.SetTenantModules(modulesByKind)
	}
	// tenants.core.cozystack.io serves the apps Tenant storage under the core
	// group, so it is built once the apps storages are.
	var coreTenants tenantstorage.Backend
	if tenantStorage != nil {
		coreTenants = tenantStorage
	}
	if err := InstallStaticAPIGroups(s.GenericAPIServer, cli, watchCli, dyn, c.ServeSDN, c.CredentialsCOSIWait, coreTenants); err != nil {
		return nil, err
	}
	if err := InstallAppsAPIGroup(s.GenericAPIServer, appsV1alpha1Storage); err != nil {
		return nil, err
	}

	return s, nil
}

// InstallStaticAPIGroups registers core.cozystack.io and, when serveSDN is
// set, sdn.cozystack.io. Removing only the sdn APIService is not enough where
// another server owns the group: kube-aggregator still merges this server's
// /openapi/v3 index, so both backends list the group-version and fetching its
// OpenAPI fails on a redirect whenever the two disagree on the hash.
// credentialsCOSIWait bounds the wait of a mint or a revoke on an
// engine-issued credential; zero keeps the default. tenants, when not nil,
// is the apps Tenant storage that tenants.core.cozystack.io is served over.
func InstallStaticAPIGroups(server *genericapiserver.GenericAPIServer, cli client.Client, watchCli client.WithWatch, dyn dynamic.Interface, serveSDN bool, credentialsCOSIWait time.Duration, tenants tenantstorage.Backend) error {
	// --- static, cluster-scoped resource for core group ---
	coreV1alpha1Storage := map[string]rest.Storage{}
	if tenants != nil {
		coreV1alpha1Storage["tenants"] = cozyregistry.RESTInPeace(tenantstorage.NewREST(tenants))
	}
	coreV1alpha1Storage["tenantnamespaces"] = cozyregistry.RESTInPeace(
		tenantnamespacestorage.NewREST(cli, watchCli),
	)
	coreV1alpha1Storage["tenantsecrets"] = cozyregistry.RESTInPeace(
		tenantsecretstorage.NewREST(cli, watchCli),
	)
	coreV1alpha1Storage["tenantmodules"] = cozyregistry.RESTInPeace(
		tenantmodulestorage.NewREST(cli, watchCli),
	)
	optionProviders := optionstorage.DefaultProviders(dyn)
	optionProviders["gpuclass"] = optionstorage.GPUClassProvider(dyn, applicationstorage.GPURemainingBudget(watchCli))
	coreV1alpha1Storage["options"] = cozyregistry.RESTInPeace(
		optionstorage.NewRESTWithParams(
			optionProviders,
			optionstorage.DefaultParamProviders(dyn),
		),
	)
	coreV1alpha1Storage["taps"] = cozyregistry.RESTInPeace(
		tapstorage.NewREST(dyn),
	)
	credentials := credentialstorage.NewREST(cli, watchCli)
	if credentialsCOSIWait > 0 {
		credentials.SetCOSIWait(credentialsCOSIWait)
	}
	coreV1alpha1Storage["credentials"] = cozyregistry.RESTInPeace(credentials)
	coreV1alpha1Storage["credentials/mint"] = credentialstorage.NewMintREST(credentials)
	coreV1alpha1Storage["credentials/revoke"] = credentialstorage.NewRevokeREST(credentials)

	coreApiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(core.GroupName, Scheme, metav1.ParameterCodec, Codecs)
	coreApiGroupInfo.VersionedResourcesStorageMap["v1alpha1"] = coreV1alpha1Storage
	if err := server.InstallAPIGroup(&coreApiGroupInfo); err != nil {
		return err
	}

	if !serveSDN {
		return nil
	}

	// --- static, namespaced resource for sdn group ---
	sdnV1alpha1Storage := map[string]rest.Storage{}
	sdnV1alpha1Storage["securitygroups"] = cozyregistry.RESTInPeace(
		securitygroupstorage.NewREST(cli, watchCli),
	)

	sdnApiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(sdn.GroupName, Scheme, metav1.ParameterCodec, Codecs)
	sdnApiGroupInfo.VersionedResourcesStorageMap["v1alpha1"] = sdnV1alpha1Storage
	return server.InstallAPIGroup(&sdnApiGroupInfo)
}

// InstallAppsAPIGroup registers the apps.cozystack.io API group on the given
// server using the provided storage map (plural name → rest.Storage).
func InstallAppsAPIGroup(server *genericapiserver.GenericAPIServer, storage map[string]rest.Storage) error {
	info := genericapiserver.NewDefaultAPIGroupInfo(apps.GroupName, Scheme, metav1.ParameterCodec, Codecs)
	info.NegotiatedSerializer = kindPreservingSerializer{Codecs}
	info.VersionedResourcesStorageMap["v1alpha1"] = storage
	return server.InstallAPIGroup(&info)
}

func mustGetInformers(ctx context.Context, mgr ctrl.Manager, types ...client.Object) error {
	for i := range types {
		if _, err := mgr.GetCache().GetInformer(ctx, types[i]); err != nil {
			return fmt.Errorf("failed to get informer for %T: %w", types[i], err)
		}
	}
	return nil
}
