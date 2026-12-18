package controller

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/connection"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
)

var lookupNetworkHosts = net.DefaultResolver.LookupHost

func (r *EndpointReconciler) reconcileEndpointNetworkPolicy(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	runtime duckruntime.Config,
) error {
	name := workloadName(endpoint.Name)
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: endpointNetworkPolicyName(endpoint.Name), Namespace: endpoint.Namespace,
	}}
	targets, err := r.externalEgressTargets(ctx, endpoint, runtime.EgressTargets)
	if err != nil {
		return fmt.Errorf("classify endpoint egress targets: %w", err)
	}
	egress, err := endpointEgressRules(ctx, targets)
	if err != nil {
		return fmt.Errorf("resolve endpoint egress policy: %w", err)
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		if err := r.claimOwnedObject(endpoint, policy); err != nil {
			return err
		}
		policy.Labels = map[string]string{
			endpointLabel:  name,
			managedByLabel: managedByValue,
		}
		policy.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{endpointLabel: name},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      egress,
		}
		return nil
	})
	return err
}

func (r *EndpointReconciler) externalEgressTargets(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	targets []connection.NetworkTarget,
) ([]connection.NetworkTarget, error) {
	external := make([]connection.NetworkTarget, 0, len(targets))
	for _, target := range targets {
		if net.ParseIP(target.Host) != nil || strings.Contains(target.Host, ".") {
			external = append(external, target)
			continue
		}
		service := &corev1.Service{}
		err := r.Get(ctx, client.ObjectKey{
			Namespace: endpoint.Namespace,
			Name:      target.Host,
		}, service)
		switch {
		case err == nil:
			// The same-namespace pod rule covers Service traffic without
			// relying on a mutable ClusterIP.
			continue
		case apierrors.IsNotFound(err):
			external = append(external, connection.NetworkTarget{
				Host: target.Host + "." + endpoint.Namespace + ".svc",
				Port: target.Port,
			})
		default:
			return nil, err
		}
	}
	return external, nil
}

func endpointNetworkPolicyName(endpointName string) string {
	return workloadLikeName(workloadName(endpointName), "-egress")
}

func endpointEgressRules(
	ctx context.Context,
	targets []connection.NetworkTarget,
) ([]networkingv1.NetworkPolicyEgressRule, error) {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	rules := []networkingv1.NetworkPolicyEgressRule{
		{
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &udp, Port: &dns},
				{Protocol: &tcp, Port: &dns},
			},
		},
		{
			// The endpoint's catalog, storage gateway, activation gateway, peer
			// replicas, and jobs are tenant-scoped to this namespace.
			To: []networkingv1.NetworkPolicyPeer{{
				PodSelector: &metav1.LabelSelector{},
			}},
		},
	}
	seen := make(map[string]struct{})
	for _, target := range targets {
		host := target.Host
		if host == "" || target.Port == 0 {
			return nil, fmt.Errorf("network target host and port are required")
		}
		addresses, err := lookupNetworkHosts(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve %q: %w", host, err)
		}
		sort.Strings(addresses)
		peers := make([]networkingv1.NetworkPolicyPeer, 0, len(addresses))
		for _, address := range addresses {
			ip := net.ParseIP(address)
			if ip == nil {
				return nil, fmt.Errorf("resolve %q returned invalid IP %q", host, address)
			}
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			cidr := address + "/" + strconv.Itoa(bits)
			key := cidr + ":" + strconv.FormatInt(int64(target.Port), 10)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			peers = append(peers, networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{CIDR: cidr},
			})
		}
		if len(peers) != 0 {
			port := intstr.FromInt32(target.Port)
			rules = append(rules, networkingv1.NetworkPolicyEgressRule{
				To:    peers,
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			})
		}
	}
	return rules, nil
}
