package connection

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	DefaultAdapter   = "generic"
	maxStartupSQLLen = 64 * 1024
	keyStartupSQL    = "startupSQL"
)

type Adapter interface {
	Name() string
	Resolve(secret *corev1.Secret, endpoint *duckdbv1alpha1.DuckDBEndpoint) (ResolvedConnection, error)
}

type StartupConfig struct {
	SQL string
}

type SecretMountReference struct {
	Name string
}

type Registry struct {
	adapters map[string]Adapter
}

type UnknownAdapterError struct {
	Name string
}

func (e UnknownAdapterError) Error() string {
	return fmt.Sprintf("connection adapter %q is not registered", e.Name)
}

func NewRegistry(adapters ...Adapter) (*Registry, error) {
	registry := &Registry{adapters: make(map[string]Adapter, len(adapters))}
	for _, adapter := range adapters {
		if adapter == nil {
			return nil, fmt.Errorf("connection adapter is nil")
		}
		name := strings.TrimSpace(adapter.Name())
		if name == "" {
			return nil, fmt.Errorf("connection adapter name is empty")
		}
		if _, exists := registry.adapters[name]; exists {
			return nil, fmt.Errorf("connection adapter %q is registered more than once", name)
		}
		registry.adapters[name] = adapter
	}
	return registry, nil
}

func DefaultRegistry() *Registry {
	registry, err := NewRegistry(GenericAdapter{}, DuckLakeAdapter{})
	if err != nil {
		panic(err)
	}
	return registry
}

func (r *Registry) Resolve(
	name string,
	secret *corev1.Secret,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (ResolvedConnection, error) {
	if name == "" {
		name = DefaultAdapter
	}
	adapter, ok := r.adapters[name]
	if !ok {
		return ResolvedConnection{}, UnknownAdapterError{Name: name}
	}
	if _, err := validateStartupSQL(secret); err != nil {
		return ResolvedConnection{}, err
	}
	resolved, err := adapter.Resolve(secret, endpoint)
	if err != nil {
		return ResolvedConnection{}, err
	}
	resolved.Startup.SQL, err = validateStartupSQLText(resolved.Startup.SQL, secret)
	if err != nil {
		return ResolvedConnection{}, err
	}
	return resolved, nil
}

func (r *Registry) Has(name string) bool {
	if name == "" {
		name = DefaultAdapter
	}
	_, ok := r.adapters[name]
	return ok
}

func Resolve(secret *corev1.Secret, endpoint *duckdbv1alpha1.DuckDBEndpoint) (ResolvedConnection, error) {
	return DefaultRegistry().Resolve(endpoint.Spec.Target.Adapter, secret, endpoint)
}

type GenericAdapter struct{}

func (GenericAdapter) Name() string {
	return DefaultAdapter
}

func (GenericAdapter) Resolve(
	secret *corev1.Secret,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (ResolvedConnection, error) {
	resolved, err := resolveCommon(secret, endpoint)
	if err != nil {
		return ResolvedConnection{}, err
	}
	startupSQL, err := validateStartupSQL(secret)
	if err != nil {
		return ResolvedConnection{}, err
	}
	resolved.Startup.SQL = startupSQL
	resolved.SecretMount.Name = secret.Name
	return resolved, nil
}
