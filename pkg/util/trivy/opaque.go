// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && (docker || containerd || crio)

package trivy

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	trivycache "github.com/aquasecurity/trivy/pkg/cache"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
)

// opaqueWhiteout is the tar entry by which an image layer marks its parent
// directory opaque: the directory hides what the layers below hold there.
const opaqueWhiteout = ".wh..wh..opq"

// opaqueDirsFunc returns the directories that each of layers marks opaque,
// keyed by DiffID, slash-separated and relative to the layer root. The layers
// come in image-config order, the bottom one first.
type opaqueDirsFunc func(ctx context.Context, layers []ftypes.LayerPath) (map[string][]string, error)

// errOpaqueNeedsSysAdmin reports that the Agent lacks CAP_SYS_ADMIN in the
// initial user namespace, without which the kernel reports every trusted
// extended attribute absent.
var errOpaqueNeedsSysAdmin = errors.New("reading the opaque markers of containerd layers needs the SYS_ADMIN capability in the host user namespace")

// opaqueLayers returns the indexes of the layers whose opaque directories an
// opaqueDirsFunc reads: every layer above the bottom one, whose opaque
// directories hide nothing, and each DiffID once.
func opaqueLayers(layers []ftypes.LayerPath) []int {
	var idx []int
	seen := make(map[string]bool)
	for i := 1; i < len(layers); i++ {
		if !seen[layers[i].DiffID] {
			seen[layers[i].DiffID] = true
			idx = append(idx, i)
		}
	}
	return idx
}

// opaqueCache adds to the blob of each layer the directories that the layer
// marks opaque, from which the applier then drops what the lower layers
// hold. Trivy's walk of a layer directory skips directories, so its own
// opaque check never runs.
type opaqueCache struct {
	trivycache.Cache
	dirs map[string][]string // by DiffID
}

func (c opaqueCache) PutBlob(ctx context.Context, blobID string, blob ftypes.BlobInfo) error {
	if dirs := c.dirs[blob.DiffID]; len(dirs) > 0 {
		blob.OpaqueDirs = append(slices.Clone(blob.OpaqueDirs), dirs...)
	}
	return c.Cache.PutBlob(ctx, blobID, blob)
}

// tarSplitEntry is an entry of the tar-split metadata that Docker and
// containers/storage keep for each layer, one JSON object per line, gzip
// compressed (github.com/vbatts/tar-split/tar/storage). An entry of type
// tarSplitFile names a file of the layer tar, in Name when the name is valid
// UTF-8 and in NameRaw otherwise.
type tarSplitEntry struct {
	Type    int    `json:"type"`
	Name    string `json:"name"`
	NameRaw []byte `json:"name_raw"`
}

const tarSplitFile = 1

// readTarSplitOpaqueDirs returns the directories that the layer whose
// tar-split metadata is in file marks opaque.
func readTarSplitOpaqueDirs(file string) ([]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	defer zr.Close()

	var dirs []string
	dec := json.NewDecoder(zr)
	for {
		var e tarSplitEntry
		err := dec.Decode(&e)
		if errors.Is(err, io.EOF) {
			return dirs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if e.Type != tarSplitFile {
			continue
		}
		name := e.Name
		if name == "" {
			name = string(e.NameRaw)
		}
		if dir, ok := opaqueDir(name); ok {
			dirs = append(dirs, dir)
		}
	}
}

// opaqueDir returns the directory, below the layer root, that the layer tar
// entry name marks opaque.
func opaqueDir(name string) (string, bool) {
	dir, base := path.Split(strings.TrimLeft(path.Clean("/"+name), "/"))
	dir = strings.TrimSuffix(dir, "/")
	if base != opaqueWhiteout || dir == "" {
		return "", false
	}
	return dir, true
}

// readErrors keeps the first of the errors met while reading the opaque
// directories of an image, and counts them.
type readErrors struct {
	first error
	n     int
}

func (e *readErrors) add(err error) {
	if e.first == nil {
		e.first = err
	}
	e.n++
}

func (e *readErrors) err() error {
	switch {
	case e.n == 2:
		return fmt.Errorf("%w, and 1 more error", e.first)
	case e.n > 2:
		return fmt.Errorf("%w, and %d more errors", e.first, e.n-1)
	}
	return e.first
}

// walkOpaqueDirs returns the directories of the opaqueLayers of layers for
// which opaque reports true, with an error for the directories it could not
// read. It skips the inside of an opaque directory, which hides all the lower
// layers hold below it.
func walkOpaqueDirs(ctx context.Context, layers []ftypes.LayerPath, opaque func(path string) (bool, error)) (map[string][]string, error) {
	var errs readErrors
	dirs := make(map[string][]string)
	for _, i := range opaqueLayers(layers) {
		l := layers[i]
		err := filepath.WalkDir(l.Path, func(p string, d fs.DirEntry, err error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err != nil {
				errs.add(err)
				return nil
			}
			if !d.IsDir() || p == l.Path {
				return nil
			}
			ok, err := opaque(p)
			if err != nil {
				errs.add(fmt.Errorf("%s: %w", p, err))
				return nil
			}
			if !ok {
				return nil
			}
			rel, err := filepath.Rel(l.Path, p)
			if err != nil {
				return err
			}
			dirs[l.DiffID] = append(dirs[l.DiffID], filepath.ToSlash(rel))
			return filepath.SkipDir
		})
		if err != nil {
			return nil, fmt.Errorf("walk of layer %s: %w", l.DiffID, err)
		}
	}
	return dirs, errs.err()
}

// computeChainIDs returns the chainID at each level of diffIDs, in
// image-config (bottom-up) order. It copies first because
// identity.ChainIDs mutates its argument in place.
func computeChainIDs(diffIDs []digest.Digest) []digest.Digest {
	if len(diffIDs) == 0 {
		return nil
	}
	out := slices.Clone(diffIDs)
	identity.ChainIDs(out)
	return out
}
