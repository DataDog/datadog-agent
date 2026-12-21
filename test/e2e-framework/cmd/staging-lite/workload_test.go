// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"io/fs"
	"path"
	"strings"
	"testing"
)

// TestCatalog checks every workload of the catalog: its description, its manifests, and its build.
func TestCatalog(t *testing.T) {
	catalog, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog) == 0 {
		t.Fatal("empty catalog")
	}
	categories := map[string]bool{"traces": true, "dogstatsd": true, "logs": true, "integrations": true, "security": true}
	for name, w := range catalog {
		t.Run(name, func(t *testing.T) {
			if !categories[w.Category] {
				t.Errorf("unknown category %q", w.Category)
			}
			if w.Summary == "" || w.Staging == "" || w.Source == "" {
				t.Error("summary, staging and source are required")
			}
			b, err := workloadsFS.ReadFile(path.Join("workloads", name, "manifests.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			objects, err := decodeManifests(string(b))
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) == 0 {
				t.Fatal("no manifests")
			}
			for _, obj := range objects {
				if obj.GetNamespace() != "" {
					t.Errorf("%s %s sets a namespace: workload up puts it in %s", obj.GetKind(), obj.GetName(), w.namespace())
				}
			}
			_, err = fs.Stat(workloadsFS, path.Join("workloads", name, "build", "Dockerfile"))
			hasBuild := err == nil
			if usesImage := strings.Contains(string(b), "${IMAGE}"); usesImage != hasBuild {
				t.Errorf("manifests use ${IMAGE}: %v, but build/Dockerfile exists: %v", usesImage, hasBuild)
			}
		})
	}
}

func TestDecodeManifests(t *testing.T) {
	objects, err := decodeManifests("---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\n\n---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: b}\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects[0].GetName() != "a" || objects[1].GetKind() != "Deployment" {
		t.Fatalf("unexpected objects: %v", objects)
	}
	if _, err := decodeManifests("apiVersion: v1\nkind: ConfigMap\n"); err == nil {
		t.Fatal("a manifest without a name must be rejected")
	}
}

func TestContentHash(t *testing.T) {
	a := contentHash(map[string][]byte{"Dockerfile": []byte("FROM x"), "app.py": []byte("print()")})
	b := contentHash(map[string][]byte{"app.py": []byte("print()"), "Dockerfile": []byte("FROM x")})
	if a != b {
		t.Fatal("the hash must not depend on the order of the files")
	}
	if a == contentHash(map[string][]byte{"Dockerfile": []byte("FROM y"), "app.py": []byte("print()")}) {
		t.Fatal("the hash must change with the content")
	}
	// A file's content must not be able to pass for another file's name.
	if contentHash(map[string][]byte{"a": []byte("b")}) == contentHash(map[string][]byte{"ab": nil}) {
		t.Fatal("ambiguous hash")
	}
}

func TestSelectWorkloads(t *testing.T) {
	catalog := map[string]workload{"a": {Name: "a"}, "b": {Name: "b"}}
	all, err := selectWorkloads(catalog, []string{"all"})
	if err != nil || len(all) != 2 {
		t.Fatalf("all: %v, %v", all, err)
	}
	if _, err := selectWorkloads(catalog, []string{"c"}); err == nil {
		t.Fatal("an unknown workload must be rejected")
	}
	if _, err := selectWorkloads(catalog, nil); err == nil {
		t.Fatal("no workload must be rejected")
	}
}
