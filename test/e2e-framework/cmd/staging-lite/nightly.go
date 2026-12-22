// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

const (
	// nightlyRepository holds the Agent images built from main every night.
	nightlyRepository = defaultRegistry + "/agent-dev"
	// nightlyTag always points at the latest nightly of main.
	nightlyTag = "nightly-main-py3"
	// nightlyTagsURL lists the tags of nightlyRepository.
	nightlyTagsURL = "https://" + defaultRegistry + "/v2/agent-dev/tags/list"
)

// nightlyPinnedTag matches the tag that names the main commit of a nightly, e.g. nightly-main-1a2b3c4d-py3.
var nightlyPinnedTag = regexp.MustCompile(`^nightly-main-[0-9a-f]{7,40}-py3$`)

// latestNightly returns the image of the latest nightly of main, with the tag that names its commit
// rather than nightlyTag: the reports and the dddev links say which commit runs, and a node that already
// has an older image under nightlyTag doesn't keep running it.
func latestNightly(ctx context.Context, client *http.Client) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// The registry lists every manifest of the repository with its tags, on top of the tags themselves.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nightlyTagsURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("looking up the latest nightly (pass --agent-image to choose an image): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("looking up the latest nightly (pass --agent-image to choose an image): %s: %s", resp.Status, b)
	}
	tag, err := pinnedNightlyTag(resp.Body)
	if err != nil {
		return "", err
	}
	return nightlyRepository + ":" + tag, nil
}

// pinnedNightlyTag reads a tag list of the registry and returns the tag naming the commit of the image
// nightlyTag points at.
func pinnedNightlyTag(r io.Reader) (string, error) {
	var list struct {
		Tags     []string `json:"tags"`
		Manifest map[string]struct {
			Tag []string `json:"tag"`
		} `json:"manifest"`
	}
	if err := json.NewDecoder(r).Decode(&list); err != nil {
		return "", fmt.Errorf("reading the tags of %s: %w", nightlyRepository, err)
	}
	found := false
	for _, t := range list.Tags {
		found = found || t == nightlyTag
	}
	if !found {
		return "", fmt.Errorf("%s has no %s tag: pass --agent-image to choose an image", nightlyRepository, nightlyTag)
	}
	for _, m := range list.Manifest {
		latest := false
		for _, t := range m.Tag {
			latest = latest || t == nightlyTag
		}
		if !latest {
			continue
		}
		for _, t := range m.Tag {
			if nightlyPinnedTag.MatchString(t) {
				return t, nil
			}
		}
	}
	return "", fmt.Errorf("no tag of %s names the commit of %s: pass --agent-image to choose an image", nightlyRepository, nightlyTag)
}
