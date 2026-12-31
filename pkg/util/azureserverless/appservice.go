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
	"runtime"
	"strings"
)

// ProductionSlot is the slot name of the App Service site itself.
const ProductionSlot = "production"

// slotNameSetting is the app setting with the slot name. A deployment slot
// setting stays with its slot in a swap.
const slotNameSetting = "DD_AAS_SLOT_NAME"

const classicHostnameDomain = "azurewebsites.net"

// Lengths in the first label of a slot host name, as slotFromHostname shows.
const (
	classicSitePrefixLength   = 40
	uniqueSitePrefixLength    = 23
	classicSlotLabelMaxLength = 59
)

var (
	validSlotName        = regexp.MustCompile(`^[a-z0-9-]+$`)
	uniqueHostnameDomain = regexp.MustCompile(`^[a-z0-9-]+-\d{2}\.azurewebsites\.net$`)
	// uniqueHostnameHash captures the first label of a unique default host
	// name without its hash suffix.
	uniqueHostnameHash = regexp.MustCompile(`^(?P<rest>.*)-[a-z0-9]{16}$`)
)

// ErrSlotNameMayBeShortened reports a classic slot label at the maximum
// length. The slot name in the label can then be the start of a longer name.
var ErrSlotNameMayBeShortened = errors.New("the first label of the host name has the maximum length of a classic slot label")

// Slot returns the deployment slot of the current process. It returns an
// error when it cannot find the slot, and then the slot is empty. An error that
// wraps ErrSlotNameMayBeShortened comes with the slot name of the host name,
// which the caller can use.
func Slot() (string, error) {
	return slotFromEnvironment(runtime.GOOS, os.Getenv)
}

// slotFromEnvironment returns the lowercase value of the slot name setting.
// Without the setting, it uses the default host name on Windows only: on other
// platforms, the default host name can keep the value of the other slot after
// a swap. goos is a runtime.GOOS value.
func slotFromEnvironment(goos string, getenv func(string) string) (string, error) {
	if setting := strings.TrimSpace(getenv(slotNameSetting)); setting != "" {
		slot := strings.ToLower(setting)
		if !validSlotName.MatchString(slot) {
			return "", fmt.Errorf("%s %q is not a valid slot name", slotNameSetting, setting)
		}
		return slot, nil
	}
	if goos != "windows" {
		return "", fmt.Errorf("%s is not set", slotNameSetting)
	}
	defaultHostname := getenv("WEBSITE_DEFAULT_HOSTNAME")
	siteName := getenv("WEBSITE_SITE_NAME")
	slot, err := slotFromHostname(defaultHostname, siteName)
	if err != nil {
		err = fmt.Errorf("%s is not set, so the slot comes from WEBSITE_DEFAULT_HOSTNAME %q and WEBSITE_SITE_NAME %q: %w", slotNameSetting, defaultHostname, siteName, err)
	}
	return slot, err
}

// slotFromHostname returns ProductionSlot for the production slot, or the
// lowercase slot name for another slot. Host names are case-insensitive, so
// the comparison is in lowercase. Its errors follow the contract of Slot.
//
// It reads the first label of the default host name. Apps created with the
// secure unique default hostname option use the unique format, and all other
// apps use the classic format:
//
//	classic  <site>.azurewebsites.net                         production
//	         <site prefix>-<slot>.azurewebsites.net           <slot>
//	unique   <site>-<hash>.<region>-<NN>.azurewebsites.net    production
//	         <site prefix>-<slot>-<hash>.<region>-<NN>....    <slot>
//
//	<site>         the site name, in full
//	<site prefix>  the start of <site>: classicSitePrefixLength or
//	               uniqueSitePrefixLength characters
//	<slot>         in a classic label, the end can be cut, so that the label
//	               has classicSlotLabelMaxLength characters
//	<hash>         a fixed-length hash, different in each slot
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
		return slotFromLabel(match[uniqueHostnameHash.SubexpIndex("rest")], siteName, uniqueSitePrefixLength)
	case domain == classicHostnameDomain:
		slot, err := slotFromLabel(label, siteName, classicSitePrefixLength)
		if err == nil && slot != ProductionSlot && len(label) >= classicSlotLabelMaxLength {
			return slot, fmt.Errorf("%w, so the slot name %q can be the start of a longer name", ErrSlotNameMayBeShortened, slot)
		}
		return slot, err
	default:
		return "", errors.New("the host name has an unknown domain")
	}
}

// slotFromLabel returns the slot of a first label without its hash.
func slotFromLabel(label, siteName string, sitePrefixLength int) (string, error) {
	if label == siteName {
		return ProductionSlot, nil
	}
	sitePrefix := siteName[:min(len(siteName), sitePrefixLength)] + "-"
	if slot, found := strings.CutPrefix(label, sitePrefix); found && slot != "" {
		return slot, nil
	}
	return "", errors.New("the first label of the host name does not start with the site prefix")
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
