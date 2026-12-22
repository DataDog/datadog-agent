// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package aggregator

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/zstd"

	"github.com/DataDog/datadog-agent/test/fakeintake/api"
)

var generateFixture = flag.Bool("generate", false, "generate fixture")

// A PayloadItem is the interface for payload items stored in a generic aggregator
type PayloadItem interface {
	name() string
	GetTags() []string
	GetCollectedTime() time.Time
}

type parseFunc[P PayloadItem] func(payload api.Payload) (items []P, err error)

// Aggregator is a generic payload aggregator
type Aggregator[P PayloadItem] struct {
	payloadsByName map[string][]P
	parse          parseFunc[P]

	mutex sync.RWMutex
}

const (
	encodingGzip     = "gzip"
	encodingZstd     = "zstd"
	encodingEmpty    = ""
	encodingJSON     = "application/json"
	encodingDeflate  = "deflate"
	encodingProtobuf = "protobuf"
)

func newAggregator[P PayloadItem](parse parseFunc[P]) Aggregator[P] {
	return Aggregator[P]{
		payloadsByName: map[string][]P{},
		parse:          parse,
		mutex:          sync.RWMutex{},
	}
}

// MarshalJSON implements json.Marshaler so that the unexported payloadsByName
// map is included in JSON output (e.g. from the fakeintake CLI client).
func (agg *Aggregator[P]) MarshalJSON() ([]byte, error) {
	agg.mutex.RLock()
	defer agg.mutex.RUnlock()
	return json.Marshal(agg.payloadsByName)
}

// UnmarshallPayloads parses a list of payloads and stores them in the aggregator
// It replaces the current payloads with the new ones
func (agg *Aggregator[P]) UnmarshallPayloads(payloads []api.Payload) error {
	if *generateFixture {
		_, filename, _, ok := runtime.Caller(0)
		if !ok {
			return errors.New("error generating fixture: unable to get the current file")
		}

		if len(payloads) == 0 {
			return errors.New("error generating fixture: no payloads")
		}

		dir := filepath.Dir(filename)
		// find aggregator name
		tokens := strings.Split(reflect.TypeOf(agg.parse).Name(), "/")
		aggName := tokens[len(tokens)-1]
		aggName = strings.ReplaceAll(aggName, "]", "")
		aggName = strings.ReplaceAll(aggName, "aggregator.", "")
		aggName = strings.ReplaceAll(aggName, "Payload", "")
		aggName = strings.ToLower(aggName)

		return os.WriteFile(filepath.Join(dir, fmt.Sprintf("fixtures/%s_bytes", aggName)), payloads[0].Data, 0644)
	}
	fmt.Print(reflect.TypeOf(agg).Name())
	// build new map
	payloadsByName := map[string][]P{}
	for _, p := range payloads {
		payloads, err := agg.parse(p)
		if err != nil {
			return err
		}

		for _, item := range payloads {
			if _, found := payloadsByName[item.name()]; !found {
				payloadsByName[item.name()] = []P{}
			}
			payloadsByName[item.name()] = append(payloadsByName[item.name()], item)
		}
	}
	agg.replace(payloadsByName)

	return nil
}

// ContainsPayloadName return true if name match one of the payloads
func (agg *Aggregator[P]) ContainsPayloadName(name string) bool {
	return len(agg.GetPayloadsByName(name)) != 0
}

// ContainsPayloadNameAndTags return true if the payload name exist and on of the payloads contains all the tags
func (agg *Aggregator[P]) ContainsPayloadNameAndTags(name string, tags []string) bool {
	payloads := agg.GetPayloadsByName(name)

	for _, payloadItem := range payloads {
		if AreTagsSubsetOfOtherTags(tags, payloadItem.GetTags()) {
			return true
		}
	}

	return false
}

// GetNames return the names of the payloads
func (agg *Aggregator[P]) GetNames() []string {
	names := agg.getNamesUnsorted()
	sort.Strings(names)
	return names
}

func (agg *Aggregator[P]) getNamesUnsorted() []string {
	agg.mutex.RLock()
	defer agg.mutex.RUnlock()
	names := make([]string, 0, len(agg.payloadsByName))
	for name := range agg.payloadsByName {
		names = append(names, name)
	}
	return names
}

func inflate(payload []byte, encoding string) (inflated []byte, err error) {
	rc, err := getReadCloserForEncoding(payload, encoding)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	inflated, err = io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	return inflated, nil
}

// Inflate decompresses a payload according to its encoding. It is exported for
// callers that read raw payloads from routes without a typed aggregator.
func Inflate(payload []byte, encoding string) ([]byte, error) {
	return inflate(payload, encoding)
}

// InflatedSize returns the size of a payload once decoded per its encoding, without holding the
// decoded payload in memory.
func InflatedSize(payload []byte, encoding string) (int, error) {
	rc, err := getReadCloserForEncoding(payload, encoding)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	n, err := io.Copy(io.Discard, rc)
	return int(n), err
}

func getReadCloserForEncoding(payload []byte, encoding string) (rc io.ReadCloser, err error) {
	switch encoding {
	case encodingGzip:
		rc, err = gzip.NewReader(bytes.NewReader(payload))
	case encodingDeflate:
		rc, err = zlib.NewReader(bytes.NewReader(payload))
	case encodingZstd:
		rc, err = zstd.NewReader(bytes.NewReader(payload))
	default:
		rc = io.NopCloser(bytes.NewReader(payload))
	}
	return rc, err
}

// GetPayloadsByName return the payloads for the resource name
func (agg *Aggregator[P]) GetPayloadsByName(name string) []P {
	agg.mutex.RLock()
	defer agg.mutex.RUnlock()
	payloads := agg.payloadsByName[name]
	return payloads
}

// Reset the aggregation
func (agg *Aggregator[P]) Reset() {
	agg.mutex.Lock()
	defer agg.mutex.Unlock()
	agg.unsafeReset()
}

func (agg *Aggregator[P]) unsafeReset() {
	agg.payloadsByName = map[string][]P{}
}

func (agg *Aggregator[P]) replace(payloadsByName map[string][]P) {
	agg.mutex.Lock()
	defer agg.mutex.Unlock()
	agg.unsafeReset()
	maps.Copy(agg.payloadsByName, payloadsByName)
}

// FilterByTags return the payloads that match all the tags
func FilterByTags[P PayloadItem](payloads []P, tags []string) []P {
	ret := []P{}
	for _, p := range payloads {
		if AreTagsSubsetOfOtherTags(tags, p.GetTags()) {
			ret = append(ret, p)
		}
	}
	return ret
}

// AreTagsSubsetOfOtherTags return true is all tags are in otherTags
func AreTagsSubsetOfOtherTags(tags, otherTags []string) bool {
	otherTagsSet := tagsToSet(otherTags)
	for _, tag := range tags {
		if _, found := otherTagsSet[tag]; !found {
			return false
		}
	}
	return true
}

func tagsToSet(tags []string) map[string]struct{} {
	tagsSet := map[string]struct{}{}
	for _, tag := range tags {
		tagsSet[tag] = struct{}{}
	}
	return tagsSet
}
