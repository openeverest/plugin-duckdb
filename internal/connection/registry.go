package connection

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	DefaultAdapter   = "generic"
	DuckLakeAdapter  = "ducklake"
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
	registry, err := NewRegistry(GenericAdapter{}, DucklakeAdapter{})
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
	return adapter.Resolve(secret, endpoint)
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
	startupSQL, err := validatedStartupSQL(secret)
	if err != nil {
		return ResolvedConnection{}, err
	}
	resolved.Startup.SQL = startupSQL
	resolved.SecretMount.Name = secret.Name
	return resolved, nil
}

func validatedStartupSQL(secret *corev1.Secret) (string, error) {
	startupSQL := strings.TrimSpace(string(secret.Data[keyStartupSQL]))
	if len(startupSQL) > maxStartupSQLLen {
		return "", fmt.Errorf(
			"connection Secret %q startup SQL exceeds %d bytes",
			secret.Name,
			maxStartupSQLLen,
		)
	}
	if strings.IndexByte(startupSQL, 0) >= 0 {
		return "", fmt.Errorf(
			"connection Secret %q startup SQL contains a NUL byte",
			secret.Name,
		)
	}
	return startupSQL, nil
}
