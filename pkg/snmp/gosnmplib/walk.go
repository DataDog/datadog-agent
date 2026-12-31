// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package gosnmplib

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

// RootOIDs lists scan roots in the order they are tried when no OIDs are collected.
// Start below gosnmp's default .1.3.6.1.2.1 to include lower prefixes such as LLDP.
var RootOIDs = []string{".0.0", ".1.0"}

// IsEndOfMIB reports whether a PDU type terminates an SNMP walk.
func IsEndOfMIB(pduType gosnmp.Asn1BER) bool {
	return pduType == gosnmp.EndOfMibView ||
		pduType == gosnmp.NoSuchObject ||
		pduType == gosnmp.NoSuchInstance
}

// ConditionalWalk mimics gosnmp.GoSNMP.Walk, except that the walkFn can return
// a next OID to walk from. Use e.g. SkipOIDRowsNaive to skip over additional rows.
// Requests that fail or end the walk before collecting any OIDs try RootOIDs in order.
// The walk fails if no root yields any OIDs.
// This code is adapated directly from gosnmp's walk function.
func ConditionalWalk(
	ctx context.Context,
	session *gosnmp.GoSNMP,
	callInterval time.Duration,
	maxCallCount int,
	walkFn func(dataUnit gosnmp.SnmpPDU) (string, error),
) error {
	rootOIDs := RootOIDs
	rootIndex := 0
	oid := rootOIDs[rootIndex]
	requestCount := 0

RequestLoop:
	for {
		select {
		case <-ctx.Done():
			session.Logger.Printf("ConditionalWalk cancelled after %d requests", requestCount)
			return ctx.Err()
		default:
		}

		if callInterval > 0 {
			time.Sleep(callInterval)
		}

		requestCount++
		if maxCallCount > 0 && requestCount >= maxCallCount {
			session.Logger.Printf("ConditionalWalk exceeded the maximum request limit (%d)", maxCallCount)
			return fmt.Errorf("exceeded the maximum request limit (%d)", maxCallCount)
		}

		response, err := session.GetNext([]string{oid})
		if err != nil || response.Error != gosnmp.NoError {
			if oid == rootOIDs[rootIndex] && rootIndex+1 < len(rootOIDs) {
				rootIndex++
				session.Logger.Printf("ConditionalWalk failed at %s, retrying from %s", oid, rootOIDs[rootIndex])
				oid = rootOIDs[rootIndex]
				continue
			}
			if err != nil {
				return NewConnectionError(err)
			}
			session.Logger.Printf("ConditionalWalk terminated with %s", response.Error.String())
			if oid == rootOIDs[rootIndex] {
				return fmt.Errorf("no OIDs collected after %d requests", requestCount)
			}
			break RequestLoop
		}
		if len(response.Variables) == 0 || IsEndOfMIB(response.Variables[0].Type) {
			if oid == rootOIDs[rootIndex] && rootIndex+1 < len(rootOIDs) {
				rootIndex++
				session.Logger.Printf("ConditionalWalk returned no OIDs at %s, retrying from %s", oid, rootOIDs[rootIndex])
				oid = rootOIDs[rootIndex]
				continue
			}
			if oid == rootOIDs[rootIndex] {
				return fmt.Errorf("no OIDs collected after %d requests", requestCount)
			}
			break RequestLoop
		}

		lastOid := oid

		for i, pdu := range response.Variables {
			if IsEndOfMIB(pdu.Type) {
				session.Logger.Printf("ConditionalWalk terminated with type 0x%x", pdu.Type)
				break RequestLoop
			}
			// skip PDUs that are less than our next OID when we're handling
			// multiple PDUs from one getBulk
			if i > 0 {
				next, err := OIDToInts(oid)
				if err != nil {
					return err
				}
				this, err := OIDToInts(pdu.Name)
				if err != nil {
					return err
				}
				// Skip this PDU if our next OID is after this one - it means we
				// skipped it because of walkFn
				if CmpOIDs(next, this).IsAfter() {
					continue
				}
			}
			// Report our pdu
			oid, err = walkFn(pdu)
			if err != nil {
				return err
			}
			if oid == "" {
				oid = pdu.Name
			}
		}

		next, err := OIDToInts(oid)
		if err != nil {
			return err
		}
		last, err := OIDToInts(lastOid)
		if err != nil {
			return err
		}
		if !CmpOIDs(next, last).IsAfter() {
			session.Logger.Printf("Error: detected infinite cycle: next OID '%s' is not after last OID '%s'", oid, lastOid)
			return fmt.Errorf("detected infinite cycle: next OID '%s' is not after last OID '%s'", oid, lastOid)
		}
	}
	session.Logger.Printf("ConditionalWalk completed in %d requests", requestCount)
	return nil
}

// SkipOIDRowsNaive takes an OID and returns a suitable OID to pass to GetNext
// in order to fetch the next OID after the given one excluding additional table
// rows. If the OID is for a scalar value, it is returned unchanged; otherwise,
// it is the OID for a row in a table, and the returned OID will be just less
// than the first OID for the next column of the table.
//
// This is a naive, MIB-less algorithm based on the fact that if a table has OID
// X, then the TableEntry that describes the table type will have OID `X.1` and
// every column in the table will have an OID like `X.1.n`. Thus, if we grab the
// last segment other than the end that is `1` in the input OID, and increment
// the next segment by 1, there's a good chance we'll get the next row.
//
// Three caveats: first, if a table index ends in .0, this will mistake it for a
// scalar and return it. Second, if a table index contains '.1.', we will
// interpret that as the table index instead. Third, if the first row of a table
// has OID .1, then that will also be mistaken for the table entry. In all three
// of these cases, the result is that we end up grabbing additional rows of a
// table, but we will never skip over any rows or scalars, so it is safe to use
// this to determine a superset of all OIDs present on a device.
//
// It is unlikely we can do better than this without having relevant MIB data.
func SkipOIDRowsNaive(oid string) string {
	oid = strings.TrimRight(strings.TrimLeft(oid, "."), ".")
	if strings.HasSuffix(oid, ".0") { // Possibly a scalar OID
		return oid
	}
	idx := strings.LastIndex(oid, ".1.") // Try to find the table Entry OID
	if idx == -1 {                       // Not a table OID
		return oid
	}
	tableOid := oid[0:idx]
	rowFullIndex := oid[idx+3:] // +3 to skip `.1.`
	rowFirstIndex, _, _ := strings.Cut(rowFullIndex, ".")
	rowFirstIndexNum, err := strconv.Atoi(rowFirstIndex)
	if err != nil { // This shouldn't be possible unless the OID is malformed
		return oid
	}
	// `1` is the table entry oid, it's always `1`
	return tableOid + ".1." + strconv.Itoa(rowFirstIndexNum+1)
}
