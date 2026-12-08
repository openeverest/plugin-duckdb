package quota

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Scope string

const (
	ScopeEndpoint  Scope = "endpoint"
	ScopeNamespace Scope = "namespace"
	ScopeInstance  Scope = "instance"
	ScopeIdentity  Scope = "identity"
	ScopeGroup     Scope = "group"
	ScopeJob       Scope = "job"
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

type Error struct {
	Scope Scope
	Limit int32
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s quota exceeded (limit %d)", e.Scope, e.Limit)
}

type OwnershipFullError struct{}

func (*OwnershipFullError) Error() string {
	return "query ownership storage is full"
}

type Admission interface {
	Acquire(context.Context, []Dimension) (*Lease, error)
	Reserve(context.Context, Dimension, string, time.Duration) (*Lease, bool, error)
	ReleaseReservation(context.Context, Dimension, string) error
	ClaimOwner(context.Context, string, string, time.Duration) (bool, error)
	OwnerMatches(context.Context, string, string) (bool, bool, error)
}

type Lease struct {
	manager *KubernetesManager
	leases  []leasedObject
	once    sync.Once
}

type leasedObject struct {
	namespace string
	name      string
	uid       types.UID
}

type KubernetesManager struct {
	client         client.Client
	namespace      string
	ownershipSlots int
	clock          func() time.Time
}

func NewKubernetesManager(kube client.Client, namespace string) *KubernetesManager {
	return &KubernetesManager{
		client: kube, namespace: namespace, ownershipSlots: 4096,
		clock: time.Now,
	}
}

func NewTestKubernetesManager(kube client.Client, namespace string, ownershipSlots int) *KubernetesManager {
	manager := NewKubernetesManager(kube, namespace)
	manager.ownershipSlots = ownershipSlots
	return manager
}

func (m *KubernetesManager) SetClock(clock func() time.Time) {
	m.clock = clock
}

func (m *KubernetesManager) Acquire(ctx context.Context, dimensions []Dimension) (*Lease, error) {
	holder, err := randomToken()
	if err != nil {
		return nil, err
	}
	result := &Lease{manager: m}
	seen := make(map[string]struct{}, len(dimensions))
	for _, dimension := range dimensions {
		key := dimensionKey(dimension.Scope, dimension.Key)
		if _, ok := seen[key]; ok || dimension.Limits.MaxConcurrent <= 0 {
			continue
		}
		seen[key] = struct{}{}
		ttl := dimension.Limits.Timeout + 30*time.Second
		if ttl < 45*time.Second {
			ttl = 45 * time.Second
		}
		object, acquired, err := m.acquireSlot(ctx, dimension, holder, ttl)
		if err != nil {
			_ = result.Release(ctx)
			return nil, err
		}
		if !acquired {
			_ = result.Release(ctx)
			return nil, &Error{Scope: dimension.Scope, Limit: dimension.Limits.MaxConcurrent}
		}
		result.leases = append(result.leases, object)
	}
	return result, nil
}

func (m *KubernetesManager) Reserve(
	ctx context.Context,
	dimension Dimension,
	holder string,
	ttl time.Duration,
) (*Lease, bool, error) {
	holder = "r:" + shortHash(holder)
	object, acquired, idempotent, err := m.acquireNamedSlot(
		ctx, dimension, holder, ttl,
	)
	lease := &Lease{manager: m}
	if acquired || idempotent {
		lease.leases = append(lease.leases, object)
	}
	return lease, acquired || idempotent, err
}

func (m *KubernetesManager) ReleaseReservation(
	ctx context.Context,
	dimension Dimension,
	holder string,
) error {
	lease, held, err := m.Reserve(ctx, dimension, holder, time.Second)
	if err != nil || !held {
		return err
	}
	return lease.Release(ctx)
}

func (m *KubernetesManager) acquireSlot(
	ctx context.Context,
	dimension Dimension,
	holder string,
	ttl time.Duration,
) (leasedObject, bool, error) {
	object, acquired, _, err := m.acquireNamedSlot(ctx, dimension, holder, ttl)
	return object, acquired, err
}

func (m *KubernetesManager) acquireNamedSlot(
	ctx context.Context,
	dimension Dimension,
	holder string,
	ttl time.Duration,
) (leasedObject, bool, bool, error) {
	for slot := 0; slot < int(dimension.Limits.MaxConcurrent); slot++ {
		name := reservationName("q", dimension.Scope, dimension.Key, slot)
		existing := &coordinationv1.Lease{}
		err := m.client.Get(ctx, client.ObjectKey{Namespace: m.namespace, Name: name}, existing)
		switch {
		case apierrors.IsNotFound(err):
			created := m.newLease(name, holder, ttl, "admission", string(dimension.Scope))
			if err := m.client.Create(ctx, created); err == nil {
				return leasedObject{m.namespace, name, created.UID}, true, false, nil
			} else if !apierrors.IsAlreadyExists(err) {
				return leasedObject{}, false, false, err
			}
		case err != nil:
			return leasedObject{}, false, false, err
		default:
			if existing.Spec.HolderIdentity != nil && *existing.Spec.HolderIdentity == holder &&
				!m.expired(existing) {
				return leasedObject{
					m.namespace, name, existing.UID,
				}, false, true, nil
			}
			if m.expired(existing) {
				original := existing.DeepCopy()
				m.setLeaseSpec(existing, holder, ttl)
				if err := m.client.Patch(ctx, existing, client.MergeFrom(original)); err == nil {
					return leasedObject{m.namespace, name, existing.UID}, true, false, nil
				} else if !apierrors.IsConflict(err) {
					return leasedObject{}, false, false, err
				}
			}
		}
	}
	return leasedObject{}, false, false, nil
}

func (m *KubernetesManager) ClaimOwner(
	ctx context.Context,
	key, actor string,
	ttl time.Duration,
) (bool, error) {
	keyHash := shortHash(key)
	actorHash := shortHash(actor)
	holder := "o:" + keyHash + ":" + actorHash
	for probe, attempts := 0, 0; probe < 4 && attempts < 12; probe, attempts = probe+1, attempts+1 {
		index := ownerSlot(key, probe, m.ownershipSlots)
		name := reservationName("o", ScopeIdentity, strconv.Itoa(index), 0)
		object := &coordinationv1.Lease{}
		err := m.client.Get(ctx, client.ObjectKey{Namespace: m.namespace, Name: name}, object)
		switch {
		case apierrors.IsNotFound(err):
			created := m.newLease(name, holder, ttl, "ownership", "query")
			if err := m.client.Create(ctx, created); err == nil {
				return true, nil
			} else if apierrors.IsAlreadyExists(err) {
				probe--
				continue
			} else {
				return false, err
			}
		case err != nil:
			return false, err
		default:
			value := ""
			if object.Spec.HolderIdentity != nil {
				value = *object.Spec.HolderIdentity
			}
			prefix := "o:" + keyHash + ":"
			switch {
			case strings.HasPrefix(value, prefix):
				if !m.expired(object) {
					return value == holder, nil
				}
				original := object.DeepCopy()
				m.setLeaseSpec(object, holder, ttl)
				if err := m.client.Patch(ctx, object, client.MergeFrom(original)); err == nil {
					return true, nil
				} else if apierrors.IsConflict(err) {
					probe--
					continue
				} else {
					return false, err
				}
			case m.expired(object):
				original := object.DeepCopy()
				m.setLeaseSpec(object, holder, ttl)
				if err := m.client.Patch(ctx, object, client.MergeFrom(original)); err == nil {
					return true, nil
				} else if apierrors.IsConflict(err) {
					probe--
					continue
				} else {
					return false, err
				}
			}
		}
	}
	return false, &OwnershipFullError{}
}

func (m *KubernetesManager) OwnerMatches(
	ctx context.Context,
	key, actor string,
) (bool, bool, error) {
	keyHash := shortHash(key)
	want := "o:" + keyHash + ":" + shortHash(actor)
	for probe := 0; probe < 4; probe++ {
		index := ownerSlot(key, probe, m.ownershipSlots)
		name := reservationName("o", ScopeIdentity, strconv.Itoa(index), 0)
		object := &coordinationv1.Lease{}
		err := m.client.Get(ctx, client.ObjectKey{Namespace: m.namespace, Name: name}, object)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return false, false, err
		}
		value := ""
		if object.Spec.HolderIdentity != nil {
			value = *object.Spec.HolderIdentity
		}
		if strings.HasPrefix(value, "o:"+keyHash+":") && !m.expired(object) {
			return value == want, true, nil
		}
	}
	return false, false, nil
}

func (m *KubernetesManager) newLease(
	name, holder string,
	ttl time.Duration,
	purpose, scope string,
) *coordinationv1.Lease {
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: m.namespace,
		Labels: map[string]string{
			"plugin-duckdb.openeverest.io/quota-purpose": purpose,
			"plugin-duckdb.openeverest.io/quota-scope":   scope,
		},
	}}
	m.setLeaseSpec(lease, holder, ttl)
	return lease
}

func (m *KubernetesManager) setLeaseSpec(lease *coordinationv1.Lease, holder string, ttl time.Duration) {
	seconds := int32((ttl + time.Second - 1) / time.Second)
	now := metav1.NewMicroTime(m.clock().UTC())
	lease.Spec.HolderIdentity = &holder
	lease.Spec.LeaseDurationSeconds = &seconds
	lease.Spec.AcquireTime = &now
	lease.Spec.RenewTime = &now
}

func (m *KubernetesManager) expired(lease *coordinationv1.Lease) bool {
	if lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil {
		return true
	}
	return !m.clock().Before(
		lease.Spec.RenewTime.Time.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second),
	)
}

func (l *Lease) Release(ctx context.Context) error {
	if l == nil || l.manager == nil {
		return nil
	}
	var first error
	l.once.Do(func() {
		for _, leased := range l.leases {
			uid := leased.uid
			object := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
				Namespace: leased.namespace, Name: leased.name,
			}}
			options := &client.DeleteOptions{}
			if uid != "" {
				options.Preconditions = &metav1.Preconditions{UID: &uid}
			}
			err := l.manager.client.Delete(ctx, object, options)
			if err != nil && !apierrors.IsNotFound(err) && first == nil {
				first = err
			}
		}
	})
	return first
}

func randomToken() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func ownerSlot(key string, probe, slots int) int {
	value := sha256.Sum256([]byte(strconv.Itoa(probe) + "\x00" + key))
	return int(binary.BigEndian.Uint64(value[:8]) % uint64(slots))
}

func reservationName(prefix string, scope Scope, key string, slot int) string {
	return prefix + "-" + shortHash(string(scope)+"\x00"+key+"\x00"+strconv.Itoa(slot))
}

func dimensionKey(scope Scope, key string) string {
	return string(scope) + ":" + shortHash(key)
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:24]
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
