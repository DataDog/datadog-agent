// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package benchmark

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	// HostTag and CheckIDTag are the tags telling apart the Agents, and the instances of a
	// check in an Agent, in the check telemetry.
	HostTag    = "host"
	CheckIDTag = "check_id"
	// missingTag is the value dddev gives a group-by tag a timeseries lacks.
	missingTag = "N/A"
)

// TagSet returns the tags of a timeseries grouped by tags, e.g. the tag_set of a series of the
// metrics query API, by name.
func TagSet(tags []string) map[string]string {
	set := make(map[string]string, len(tags))
	for _, tag := range tags {
		name, value, _ := strings.Cut(tag, ":")
		set[name] = value
	}
	return set
}

// VerifyInstances returns an error unless series, the tag sets of the timeseries of the check
// telemetry of a check grouped by HostTag and CheckIDTag, come from exactly agents Agents
// running exactly perAgent instances of the check each, every one tagged with its check_id
// if perAgent is more than 1.
//
// Without check_id, the instances of a check in an Agent share one timeseries, holding the
// run time of whichever ran last: their sum or average would be meaningless. A single
// instance per Agent needs none, the host telling it apart, so that Agents released before
// DD_TELEMETRY_CHECKS_INSTANCE_ID can still be compared with a single instance.
func VerifyInstances(series []map[string]string, agents, perAgent int) error {
	var errs []error
	byHost := map[string][]string{}
	for _, tags := range series {
		host := tags[HostTag]
		if host == "" || host == missingTag {
			errs = append(errs, fmt.Errorf("a timeseries has no %s tag", HostTag))
			continue
		}
		checkID := tags[CheckIDTag]
		if (checkID == "" || checkID == missingTag) && perAgent > 1 {
			errs = append(errs, fmt.Errorf("the timeseries of %s has no %s tag: the Agent doesn't tag its check telemetry with the check instance (DD_TELEMETRY_CHECKS_INSTANCE_ID)", host, CheckIDTag))
			continue
		}
		byHost[host] = append(byHost[host], checkID)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if len(byHost) != agents {
		errs = append(errs, fmt.Errorf("the run times come from %d Agent(s), want %d", len(byHost), agents))
	}
	for _, host := range slices.Sorted(maps.Keys(byHost)) {
		if instances := len(byHost[host]); instances != perAgent {
			errs = append(errs, fmt.Errorf("the Agent of %s reports the run times of %d instance(s) of the check, want %d", host, instances, perAgent))
		}
	}
	return errors.Join(errs...)
}
