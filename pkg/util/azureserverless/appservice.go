// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package azureserverless gets the identity of an Azure App Service process
// from its environment values.
package azureserverless

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// ProductionSlot is the slot name of the App Service site itself.
const ProductionSlot = "production"

const classicHostnameDomain = "azurewebsites.net"

var (
	uniqueHostnameDomain = regexp.MustCompile(`^[a-z0-9-]+-\d{2}\.azurewebsites\.net$`)
	// uniqueHostnameHash captures the first label of a unique default host
	// name without its hash suffix.
	uniqueHostnameHash = regexp.MustCompile(`^(?P<rest>.*)-[a-z0-9]{16}$`)
)

// Slot returns the deployment slot of the current process. It returns an
// error with the environment values when it cannot find the slot.
func Slot() (string, error) {
	defaultHostname := os.Getenv("WEBSITE_DEFAULT_HOSTNAME")
	siteName := os.Getenv("WEBSITE_SITE_NAME")
	slot, err := slotFromHostname(defaultHostname, siteName)
	if err != nil {
		return "", fmt.Errorf("no slot for WEBSITE_DEFAULT_HOSTNAME %q and WEBSITE_SITE_NAME %q: %w", defaultHostname, siteName, err)
	}
	return slot, nil
}

// slotFromHostname returns ProductionSlot for the production slot, or the
// lowercase slot name for another slot. Host names are case-insensitive, so
// the comparison is in lowercase.
//
// The first label of the default host name has one of these forms:
//   - classic domain: <site> or <site>-<slot>
//   - unique domain: <site>-<hash> or <shortened site>-<slot>-<hash>
//
// It returns an error for each other form, and does not guess a slot.
func slotFromHostname(defaultHostname, siteName string) (string, error) {
	if defaultHostname == "" {
		return "", errors.New("the default host name is empty")
	}
	if siteName == "" {
		return "", errors.New("the site name is empty")
	}
	label, domain, _ := strings.Cut(strings.ToLower(defaultHostname), ".")
	siteName = strings.ToLower(siteName)

	switch {
	case uniqueHostnameDomain.MatchString(domain):
		match := uniqueHostnameHash.FindStringSubmatch(label)
		if match == nil {
			return "", errors.New("the host name has a unique domain, but its first label has no hash suffix")
		}
		return uniqueLabelSlot(match[uniqueHostnameHash.SubexpIndex("rest")], siteName)
	case domain == classicHostnameDomain:
		if label == siteName {
			return ProductionSlot, nil
		}
		if slot, found := strings.CutPrefix(label, siteName+"-"); found && slot != "" {
			return slot, nil
		}
		return "", errors.New("the first label of the host name does not start with the site name")
	default:
		return "", errors.New("the host name has an unknown domain")
	}
}

// uniqueLabelSlot returns the slot in the first label of a unique default host
// name, without its hash. A slot label can start with a shortened site name.
// The site name can contain "-", so a shorter prefix can move part of the site
// name into the slot. For this reason, the longest prefix comes first.
func uniqueLabelSlot(labelWithoutHash, siteName string) (string, error) {
	if labelWithoutHash == siteName {
		return ProductionSlot, nil
	}
	// A production label can also be a shortened site name, with no slot part.
	if strings.HasPrefix(siteName, labelWithoutHash) {
		return "", errors.New("the first label of the host name is a shortened site name with no slot part")
	}
	for prefixLength := len(siteName); prefixLength > 0; prefixLength-- {
		if slot, found := strings.CutPrefix(labelWithoutHash, siteName[:prefixLength]+"-"); found && slot != "" {
			return slot, nil
		}
	}
	return "", errors.New("the first label of the host name does not start with the site name")
}

// SubscriptionID returns the subscription part of a WEBSITE_OWNER_NAME value
// of the form <subscription>+<webspace>, or an empty string.
func SubscriptionID(ownerName string) string {
	subscriptionID, _, found := strings.Cut(ownerName, "+")
	if !found {
		return ""
	}
	return subscriptionID
}

// ResourceID returns the ARM resource ID of the site, or of the slot when slot
// is not empty and not ProductionSlot. It does not change the letter case of
// its inputs. It returns an empty string when the subscription, the resource
// group, or the site name is empty.
func ResourceID(subscriptionID, resourceGroup, siteName, slot string) string {
	if subscriptionID == "" || resourceGroup == "" || siteName == "" {
		return ""
	}
	resourceID := fmt.Sprintf("/subscriptions/%s/resourcegroups/%s/providers/microsoft.web/sites/%s",
		subscriptionID, resourceGroup, siteName)
	if slot != "" && slot != ProductionSlot {
		resourceID += "/slots/" + slot
	}
	return resourceID
}
