// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioners

import (
	"context"
	"fmt"
	"io"
	"os"
)

const (
	staticStackProvisionerDefaultID = "static-stack"
)

// StaticStackProvisioner is a provisioner that reads a single JSON file and
// populates a typed environment directly.
//
// # JSON file format
//
// The file must be a JSON object whose top-level keys are resource names.  Each
// value is the raw JSON payload for that resource.  Keys prefixed with "_" are
// treated as metadata and are ignored.
//
//	{
//	  "_source": "pulumi-stack-my-stack",
//	  "kubernetesCluster": { "clusterName": "my-cluster", "kubeConfig": "…" },
//	  "fakeIntake":        { "host": "localhost", "port": 8080 },
//	  "agent":             { "version": "7.x" }
//	}
//
// # Field naming and key resolution
//
// For each exported pointer field in *Env that implements [components.Importable],
// the provisioner derives a resource key using the following priority order:
//
//  1. The value of the `import` struct tag, when present.
//  2. The field name with its first letter lowercased (lowerCamelCase).
//
// The derived key is then looked up in the JSON object:
//   - Match found: [components.Importable.SetKey] is called so that
//     [environments.BuildEnvFromResources] can unmarshal the payload into the field.
//   - No match: the field is set to nil and silently skipped.
//
// # Naming convention
//
// For the provisioner to wire a field automatically, the corresponding JSON key
// must equal the lowerCamelCase form of the Go field name — unless the field
// carries an explicit `import` tag that overrides it.
//
// Given this environment struct:
//
//	type MyEnv struct {
//	    KubernetesCluster *components.KubernetesCluster `import:"kubernetesCluster"` // explicit tag
//	    FakeIntake        *components.FakeIntake                                      // → key "fakeIntake"
//	    Agent             *components.KubernetesAgent                                 // → key "agent"
//	}
//
// The expected JSON keys are "kubernetesCluster", "fakeIntake", and "agent".
// A field whose JSON key is absent from the file is set to nil (not an error);
// a JSON key that has no matching field is silently ignored.
//
// Use the `import` tag when the field name and the JSON key diverge — for
// example when a legacy snapshot uses a different naming convention, or when
// two fields of the same type would otherwise produce duplicate keys.
//
// # Embedded structs and nesting
//
// The provisioner inspects only the direct fields of *Env — it does not recurse
// into embedded structs.
//
// Value-embedded structs (e.g. CoverageBase in environments.Host) are silently
// skipped because they have kind Struct, not Ptr.  This is harmless as long as
// those helpers carry no [components.Importable] fields themselves.
//
//	// OK — CoverageBase is a value embed with no Importable fields.
//	// wireStaticEnv skips it and still finds RemoteHost, FakeIntake, Agent, Updater.
//	type Host struct {
//	    CoverageBase                      // skipped (Struct, not Ptr)
//	    RemoteHost *components.RemoteHost // → key "remoteHost"
//	    FakeIntake *components.FakeIntake // → key "fakeIntake"
//	    Agent      *components.RemoteHostAgent  // → key "agent"
//	    Updater    *components.RemoteHostUpdater // → key "updater"
//	}
//
// Embedding another environment struct by value does NOT work: its component
// pointer fields are invisible to wireStaticEnv because Go reflection reports only
// the direct (non-promoted) fields at the outermost level.
//
//	// NOT OK — RemoteHost, FakeIntake, Agent, Updater inside Host are never seen.
//	type ExtendedHost struct {
//	    Host                            // skipped (Struct, not Ptr); its fields are invisible
//	    ExtraComp *components.FakeIntake // → key "extraComp" (only this is wired)
//	}
//
// If you need to extend an existing environment, declare all component pointer
// fields directly on the outer struct and use `import` tags where the JSON keys
// must match a specific name.
//
// This design means no `import` struct tags need to be added to built-in
// environment types such as [environments.Kubernetes], and no Pulumi provisioner
// code needs to change.
type StaticStackProvisioner[Env any] struct {
	JSONStackProvisioner[Env]
	filePath string
}

var _ TypedProvisioner[any] = &StaticStackProvisioner[any]{}

// NewStaticStackProvisioner returns a new StaticStackProvisioner.
// Pass an empty id to use the default ("static-stack").
// filePath must be the path to a single JSON descriptor file.
func NewStaticStackProvisioner[Env any](id string, filePath string) *StaticStackProvisioner[Env] {
	return &StaticStackProvisioner[Env]{
		JSONStackProvisioner: *NewStaticStackProvisionerFromJSON[Env](id, nil),
		filePath:             filePath,
	}
}

// ProvisionEnv reads the JSON descriptor and delegates resource mapping and
// environment wiring to the embedded JSONStackProvisioner.
func (fp *StaticStackProvisioner[Env]) ProvisionEnv(ctx context.Context, stackName string, logger io.Writer, env *Env) (RawResources, error) {
	// On stderr: stdout may carry the caller's own output, e.g. a JSON report.
	fmt.Fprintf(os.Stderr, "Reading file: %s\n", fp.filePath)
	data, err := os.ReadFile(fp.filePath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", fp.filePath, err)
	}

	// Keep file contents local to this call so concurrent reads do not share mutable data.
	base := fp.JSONStackProvisioner
	base.data = data
	resources, err := base.ProvisionEnv(ctx, stackName, logger, env)
	if err != nil {
		return nil, fmt.Errorf("loading %s: %w", fp.filePath, err)
	}
	return resources, nil
}
