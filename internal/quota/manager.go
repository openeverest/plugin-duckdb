package quota

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

type Scope string

const (
	ScopeEndpoint  Scope = "endpoint"
	ScopeNamespace Scope = "namespace"
	ScopeInstance  Scope = "instance"
	ScopeIdentity  Scope = "identity"
	ScopeGroup     Scope = "group"
)

type Limits struct {
	MaxConcurrent  int32
	Timeout        time.Duration
	MaxResultRows  int64
	MaxResultBytes int64
}

type Dimension struct {
	Scope  Scope
	Key    string
	Limits Limits
}

type Lease struct {
	manager *Manager
	owned   []Dimension
	once    sync.Once
}

type bucket struct {
	active int32
}

type Manager struct {
	mu     sync.Mutex
	active map[string]*bucket
}

type Error struct {
	Scope Scope
	Limit int32
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s query quota exceeded (limit %d)", e.Scope, e.Limit)
}

func NewManager() *Manager {
	return &Manager{active: make(map[string]*bucket)}
}

func (m *Manager) Acquire(dimensions []Dimension) (*Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := &Lease{manager: m}
	seen := make(map[string]struct{}, len(dimensions))
	for _, dimension := range dimensions {
		if dimension.Limits.MaxConcurrent <= 0 {
			continue
		}
		key := dimensionKey(dimension.Scope, dimension.Key)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		value := m.active[key]
		if value != nil && value.active >= dimension.Limits.MaxConcurrent {
			for _, owned := range lease.owned {
				ownedKey := dimensionKey(owned.Scope, owned.Key)
				m.active[ownedKey].active--
			}
			return nil, &Error{Scope: dimension.Scope, Limit: dimension.Limits.MaxConcurrent}
		}
	}
	for _, dimension := range dimensions {
		if dimension.Limits.MaxConcurrent <= 0 {
			continue
		}
		key := dimensionKey(dimension.Scope, dimension.Key)
		if _, ok := seen["acquired:"+key]; ok {
			continue
		}
		seen["acquired:"+key] = struct{}{}
		value := m.active[key]
		if value == nil {
			value = &bucket{}
			m.active[key] = value
		}
		value.active++
		lease.owned = append(lease.owned, dimension)
	}
	return lease, nil
}

func (l *Lease) Release() {
	if l == nil || l.manager == nil {
		return
	}
	l.once.Do(func() {
		l.manager.mu.Lock()
		defer l.manager.mu.Unlock()
		for _, dimension := range l.owned {
			key := dimensionKey(dimension.Scope, dimension.Key)
			value := l.manager.active[key]
			if value == nil {
				continue
			}
			value.active--
			if value.active == 0 {
				delete(l.manager.active, key)
			}
		}
	})
}

func dimensionKey(scope Scope, key string) string {
	sum := sha256.Sum256([]byte(key))
	return string(scope) + ":" + hex.EncodeToString(sum[:])
}

func Tightest(values ...Limits) Limits {
	result := Limits{}
	for _, value := range values {
		result.MaxConcurrent = lowerI32(result.MaxConcurrent, value.MaxConcurrent)
		result.Timeout = lowerDuration(result.Timeout, value.Timeout)
		result.MaxResultRows = lowerI64(result.MaxResultRows, value.MaxResultRows)
		result.MaxResultBytes = lowerI64(result.MaxResultBytes, value.MaxResultBytes)
	}
	return result
}

func lowerI32(current, candidate int32) int32 {
	if candidate <= 0 {
		return current
	}
	if current == 0 || candidate < current {
		return candidate
	}
	return current
}

func lowerI64(current, candidate int64) int64 {
	if candidate <= 0 {
		return current
	}
	if current == 0 || candidate < current {
		return candidate
	}
	return current
}

func lowerDuration(current, candidate time.Duration) time.Duration {
	if candidate <= 0 {
		return current
	}
	if current == 0 || candidate < current {
		return candidate
	}
	return current
}
