// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package types

import (
	"cmp"
	"slices"
	"strings"
	"sync/atomic"
)

// MaxNamespaceLoadPerKind bounds the namespaces listed per kind in a
// NamespaceLoadReport, in both directions.
const MaxNamespaceLoadPerKind = 200

// MaxNamespaceLoadKinds bounds the kinds a NamespaceLoadReport carries.
const MaxNamespaceLoadKinds = 64

// NamespaceLoad is the load a KSM shared watch observes in one namespace.
type NamespaceLoad struct {
	Namespace string `json:"ns"`
	// Objects is the number of objects currently in the namespace.
	Objects int `json:"objects"`
	// Events is an exponentially decayed count of add, update and delete
	// events, with a half-life of a few minutes.
	Events float64 `json:"events"`
}

// Score is the load used to rank namespaces: the objects and events the API
// server sends a watch that does not exclude the namespace.
func (l NamespaceLoad) Score() float64 {
	return float64(l.Objects) + l.Events
}

// NamespaceLoadReport lists the busiest namespaces per Kubernetes kind
// ("group/Kind", e.g. "core/Pod"), at most MaxNamespaceLoadPerKind each.
//
// A cluster check runner running hash-sharded KSM sends the load it observes
// in NodeStatus. The Cluster Agent replies in StatusResponse with the load
// merged across runners, for the kinds the runner reported.
type NamespaceLoadReport struct {
	Kinds map[string][]NamespaceLoad `json:"kinds"`
}

// TopNamespaceLoad sorts loads by decreasing score, then by name, and keeps
// at most limit of them.
func TopNamespaceLoad(loads []NamespaceLoad, limit int) []NamespaceLoad {
	slices.SortFunc(loads, func(a, b NamespaceLoad) int {
		if c := cmp.Compare(b.Score(), a.Score()); c != 0 {
			return c
		}
		return strings.Compare(a.Namespace, b.Namespace)
	})
	if len(loads) > limit {
		loads = loads[:limit]
	}
	return loads
}

// NamespaceLoadExchanger produces the local namespace load report and
// receives the cluster-wide one. The KSM shared watch manager implements it.
type NamespaceLoadExchanger interface {
	// NamespaceLoadReport returns the local load, or nil when there is none.
	NamespaceLoadReport() *NamespaceLoadReport
	// SetClusterNamespaceLoad receives the cluster-wide load. It is called
	// after every report, with nil when the Cluster Agent returned none.
	SetClusterNamespaceLoad(*NamespaceLoadReport)
}

type exchangerHolder struct{ NamespaceLoadExchanger }

var namespaceLoadExchanger atomic.Pointer[exchangerHolder]

// SetNamespaceLoadExchanger registers the process's exchanger. The cluster
// checks config provider and the KSM check cannot depend on each other, so
// they meet here.
func SetNamespaceLoadExchanger(e NamespaceLoadExchanger) {
	if e == nil {
		namespaceLoadExchanger.Store(nil)
		return
	}
	namespaceLoadExchanger.Store(&exchangerHolder{e})
}

// GetNamespaceLoadExchanger returns the registered exchanger, or nil.
func GetNamespaceLoadExchanger() NamespaceLoadExchanger {
	if h := namespaceLoadExchanger.Load(); h != nil {
		return h.NamespaceLoadExchanger
	}
	return nil
}
