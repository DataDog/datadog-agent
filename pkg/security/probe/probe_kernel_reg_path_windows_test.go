// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package probe

import (
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

func TestJoinRegistryPath(t *testing.T) {
	for _, tc := range []struct {
		base, relative, expected string
	}{
		{`HKEY_LOCAL_MACHINE\SOFTWARE`, `Microsoft`, `HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft`},
		{`HKEY_LOCAL_MACHINE\SOFTWARE`, ``, `HKEY_LOCAL_MACHINE\SOFTWARE`},
		{``, `Microsoft`, `Microsoft`},
		{``, ``, ``},
	} {
		assert.Equal(t, tc.expected, joinRegistryPath(tc.base, tc.relative), "base=%q relative=%q", tc.base, tc.relative)
	}
}

func TestRegistryEventIDs(t *testing.T) {
	assert.Empty(t, registryEventIDs(map[string]bool{}))
	assert.Empty(t, registryEventIDs(map[string]bool{model.FileOpenEventType.String(): true}))

	// any registry event type needs CloseKey to keep regPathResolver accurate
	for _, eventType := range []model.EventType{
		model.CreateRegistryKeyEventType,
		model.OpenRegistryKeyEventType,
		model.DeleteRegistryKeyEventType,
		model.SetRegistryKeyValueEventType,
	} {
		ids := registryEventIDs(map[string]bool{eventType.String(): true})
		assert.Contains(t, ids, idRegCloseKey, eventType.String())
	}

	assert.Equal(t,
		[]uint16{idRegCreateKey, idRegOpenKey, idRegDeleteKey, idRegSetValueKey, idRegCloseKey},
		registryEventIDs(map[string]bool{
			model.CreateRegistryKeyEventType.String():   true,
			model.OpenRegistryKeyEventType.String():     true,
			model.DeleteRegistryKeyEventType.String():   true,
			model.SetRegistryKeyValueEventType.String(): true,
		}))
}

func TestRegistryPathResolverCloseEviction(t *testing.T) {
	rc, err := lru.New[regObjectPointer, string](16)
	require.NoError(t, err)
	wp := &WindowsProbe{regPathResolver: rc}

	const keyObject = regObjectPointer(0x1000)
	wp.computeFullPath(&createKeyArgs{keyObject: keyObject, relativeName: `\REGISTRY\MACHINE\SOFTWARE\Microsoft`})
	path, ok := wp.regPathResolver.Get(keyObject)
	require.True(t, ok)
	require.Equal(t, `HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft`, path)

	// what the CloseKey handler does
	wp.regPathResolver.Remove(keyObject)

	// the address is reused by a key whose open was not seen: a relative open
	// against it must not resolve under the closed key's path
	cka := &createKeyArgs{baseObject: keyObject, keyObject: 0x2000, relativeName: `W32Time\Config`}
	wp.computeFullPath(cka)
	assert.Equal(t, `W32Time\Config`, cka.computedFullPath)
}
