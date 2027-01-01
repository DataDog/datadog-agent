// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package probe holds probe related files
package probe

import (
	"strconv"
	"strings"

	etw "github.com/DataDog/datadog-agent/comp/etw/def"
	etwimpl "github.com/DataDog/datadog-agent/comp/etw/impl"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	idRegCreateKey     = uint16(1)  // CreateKeyArgs
	idRegOpenKey       = uint16(2)  // CraeteKeyArgs
	idRegDeleteKey     = uint16(3)  // DeleteKeyArgs
	idRegSetValueKey   = uint16(5)  // setValueKeyArgs
	idRegFlushKey      = uint16(12) // deleteKeyArgs
	idRegCloseKey      = uint16(13) // deleteKeyArgs
	idQuerySecurityKey = uint16(14) // deleteKeyArgs
	idSetSecurityKey   = uint16(15) // deleteKeyArgs

)

type regObjectPointer uint64

var (
	regprefix = `\REGISTRY`
)

/*
<template tid="task_0CreateKeyArgs">
      <data name="BaseObject" inType="win:Pointer"/>
      <data name="KeyObject" inType="win:Pointer"/>
      <data name="Status" inType="win:UInt32"/>
      <data name="Disposition" inType="win:UInt32"/>
      <data name="BaseName" inType="win:UnicodeString"/>
      <data name="RelativeName" inType="win:UnicodeString"/>
     </template>
*/

type createKeyArgs struct {
	etw.DDEventHeader
	baseObject       regObjectPointer // pointer
	keyObject        regObjectPointer //pointer
	status           uint32
	disposition      uint32
	baseName         string
	relativeName     string
	computedFullPath string
}
type openKeyArgs createKeyArgs

/*
		<template tid="task_0DeleteKeyArgs">
	      <data name="KeyObject" inType="win:Pointer"/>
	      <data name="Status" inType="win:UInt32"/>
	      <data name="KeyName" inType="win:UnicodeString"/>
	     </template>
*/
type deleteKeyArgs struct {
	etw.DDEventHeader
	keyObject        regObjectPointer
	status           uint32
	keyName          string
	computedFullPath string
}
type flushKeyArgs deleteKeyArgs
type querySecurityKeyArgs deleteKeyArgs
type setSecurityKeyArgs deleteKeyArgs

/*
<template tid="task_0SetValueKeyArgs">

	<data name="KeyObject" inType="win:Pointer"/>
	<data name="Status" inType="win:UInt32"/>
	<data name="Type" inType="win:UInt32"/>
	<data name="DataSize" inType="win:UInt32"/>
	<data name="KeyName" inType="win:UnicodeString"/>
	<data name="ValueName" inType="win:UnicodeString"/>
	<data name="CapturedDataSize" inType="win:UInt16"/>
	<data name="CapturedData" inType="win:Binary" length="CapturedDataSize"/>
	<data name="PreviousDataType" inType="win:UInt32"/>
	<data name="PreviousDataSize" inType="win:UInt32"/>
	<data name="PreviousDataCapturedSize" inType="win:UInt16"/>
	<data name="PreviousData" inType="win:Binary" length="PreviousDataCapturedSize"/>

</template>
*/
type setValueKeyArgs struct {
	etw.DDEventHeader
	keyObject                regObjectPointer
	status                   uint32
	dataType                 uint32
	dataSize                 uint32
	keyName                  string
	valueName                string
	capturedDataSize         uint16
	capturedData             []byte
	previousDataType         uint32
	previousDataSize         uint32
	capturedPreviousDataSize uint16
	previousData             []byte
	computedFullPath         string
}

func (wp *WindowsProbe) parseCreateRegistryKey(e *etw.DDEventRecord) (*createKeyArgs, error) {

	crc := &createKeyArgs{
		DDEventHeader: e.EventHeader,
	}
	data := etwimpl.GetUserData(e)

	crc.baseObject = regObjectPointer(data.GetUint64(0))
	crc.keyObject = regObjectPointer(data.GetUint64(8))
	crc.status = data.GetUint32(16)
	crc.disposition = data.GetUint32(20)

	//var nextOffset int
	//var nulltermidx int
	var nextOffset int
	crc.baseName, nextOffset, _, _ = data.ParseUnicodeString(24)
	if nextOffset == -1 {
		nextOffset = 26
	}
	crc.relativeName, _, _, _ = data.ParseUnicodeString(nextOffset)

	wp.computeFullPath(crc)
	return crc, nil
}

func translateRegistryBasePath(s string) string {
	table := map[string]string{
		"\\\\REGISTRY\\MACHINE": "HKEY_LOCAL_MACHINE",
		"\\REGISTRY\\MACHINE":   "HKEY_LOCAL_MACHINE",
		"\\\\REGISTRY\\USER":    "HKEY_USERS",
		"\\REGISTRY\\USER":      "HKEY_USERS",
	}
	for k, v := range table {
		if strings.HasPrefix(strings.ToUpper(s), k) {
			s = v + s[len(k):]
		}
	}
	return s
}
func (cka *createKeyArgs) translateBasePaths() {

	cka.relativeName = translateRegistryBasePath(cka.relativeName)

}
func (wp *WindowsProbe) parseOpenRegistryKey(e *etw.DDEventRecord) (*openKeyArgs, error) {
	cka, err := wp.parseCreateRegistryKey(e)
	if err != nil {
		return nil, err
	}
	return (*openKeyArgs)(cka), nil
}

// registryEventIDs returns the registry provider event IDs to enable for the
// given enabled event types.
func registryEventIDs(enabledEventTypes map[string]bool) []uint16 {
	regIDs := []uint16{}
	if enabledEventTypes[model.CreateRegistryKeyEventType.String()] {
		regIDs = append(regIDs, idRegCreateKey)
	}
	if enabledEventTypes[model.OpenRegistryKeyEventType.String()] {
		regIDs = append(regIDs, idRegOpenKey)
	}
	if enabledEventTypes[model.DeleteRegistryKeyEventType.String()] {
		regIDs = append(regIDs, idRegDeleteKey)
	}
	if enabledEventTypes[model.SetRegistryKeyValueEventType.String()] {
		regIDs = append(regIDs, idRegSetValueKey)
	}
	// close events evict closed key objects from regPathResolver. Without them,
	// a reused key object address resolves to the path of an unrelated key.
	if len(regIDs) > 0 {
		regIDs = append(regIDs, idRegCloseKey)
	}
	return regIDs
}

// joinRegistryPath joins a base key path and a relative name without leaving a
// trailing separator when either side is empty (e.g. opening a key relative to
// itself with an empty relative name).
func joinRegistryPath(base, relative string) string {
	if base == "" {
		return relative
	}
	if relative == "" {
		return base
	}
	return base + "\\" + relative
}

func (wp *WindowsProbe) computeFullPath(cka *createKeyArgs) {
	if strings.HasPrefix(cka.relativeName, regprefix) {
		cka.translateBasePaths()
		cka.computedFullPath = cka.relativeName
		if wp.regPathResolver.Add(cka.keyObject, cka.relativeName) {
			wp.stats.registryCacheEvictions++
		}
		return
	}
	if s, ok := wp.regPathResolver.Get(cka.keyObject); ok {
		cka.computedFullPath = s
	}
	var outstr string
	if cka.baseObject == 0 {
		outstr = joinRegistryPath(cka.baseName, cka.relativeName)
	} else {

		if s, ok := wp.regPathResolver.Get(cka.baseObject); ok {
			outstr = joinRegistryPath(s, cka.relativeName)
		} else {
			outstr = cka.relativeName
		}
	}
	if wp.regPathResolver.Add(cka.keyObject, outstr) {
		wp.stats.registryCacheEvictions++
	}
	cka.computedFullPath = outstr

}
func (cka *createKeyArgs) String() string {

	var output strings.Builder

	output.WriteString("PID: " + strconv.Itoa(int(cka.ProcessID)) + ", ")
	output.WriteString("Status: " + strconv.Itoa(int(cka.status)) + " Disposition: " + strconv.Itoa(int(cka.disposition)) + ", ")
	output.WriteString("BaseObject: " + strconv.FormatUint(uint64(cka.baseObject), 16) + ", ")
	output.WriteString("KeyObject: " + strconv.FormatUint(uint64(cka.keyObject), 16) + ", ")
	output.WriteString("Basename: " + cka.baseName + ", ")
	output.WriteString("Relativename: " + cka.relativeName + ", ")
	output.WriteString("Computedfullpath: " + cka.computedFullPath)
	return output.String()
}

func (cka *openKeyArgs) String() string {
	return (*createKeyArgs)(cka).String()
}

func (wp *WindowsProbe) parseDeleteRegistryKey(e *etw.DDEventRecord) (*deleteKeyArgs, error) {

	dka := &deleteKeyArgs{
		DDEventHeader: e.EventHeader,
	}

	data := etwimpl.GetUserData(e)

	dka.keyObject = regObjectPointer(data.GetUint64(0))
	dka.status = data.GetUint32(8)
	dka.keyName, _, _, _ = data.ParseUnicodeString(12)
	if s, ok := wp.regPathResolver.Get(dka.keyObject); ok {
		dka.computedFullPath = s
	}

	return dka, nil
}

func (wp *WindowsProbe) parseFlushKey(e *etw.DDEventRecord) (*flushKeyArgs, error) {
	dka, err := wp.parseDeleteRegistryKey(e)
	if err != nil {
		return nil, err
	}
	return (*flushKeyArgs)(dka), nil
}

// parseCloseKeyObject returns the KeyObject of a CloseKey event, the first
// field of the DeleteKeyArgs template.
func parseCloseKeyObject(e *etw.DDEventRecord) regObjectPointer {
	return regObjectPointer(etwimpl.GetUserData(e).GetUint64(0))
}
func (wp *WindowsProbe) parseQuerySecurityKeyArgs(e *etw.DDEventRecord) (*querySecurityKeyArgs, error) {
	dka, err := wp.parseDeleteRegistryKey(e)
	if err != nil {
		return nil, err
	}
	return (*querySecurityKeyArgs)(dka), nil
}
func (wp *WindowsProbe) parseSetSecurityKeyArgs(e *etw.DDEventRecord) (*setSecurityKeyArgs, error) {
	dka, err := wp.parseDeleteRegistryKey(e)
	if err != nil {
		return nil, err
	}
	return (*setSecurityKeyArgs)(dka), nil
}

func (dka *deleteKeyArgs) String() string {
	var output strings.Builder

	output.WriteString("PID: " + strconv.Itoa(int(dka.ProcessID)) + ", ")
	output.WriteString("Status: " + strconv.Itoa(int(dka.status)) + ", ")
	output.WriteString("KeyName: " + dka.keyName + "\n")
	output.WriteString("Resolved path: " + dka.computedFullPath)

	//output.WriteString("  CapturedSize: " + strconv.Itoa(int(sv.capturedPreviousDataSize)) + " pvssize: " + strconv.Itoa(int(sv.previousDataSize)) + " capturedpvssize " + strconv.Itoa(int(sv.capturedPreviousDataSize)) + "\n")
	return output.String()

}

func (fka *flushKeyArgs) String() string {
	return (*deleteKeyArgs)(fka).String()
}

//nolint:unused
func (qka *querySecurityKeyArgs) String() string {
	return (*deleteKeyArgs)(qka).String()
}

//nolint:unused
func (ska *setSecurityKeyArgs) String() string {
	return (*deleteKeyArgs)(ska).String()
}

func (wp *WindowsProbe) parseSetValueKey(e *etw.DDEventRecord) (*setValueKeyArgs, error) {

	sv := &setValueKeyArgs{
		DDEventHeader: e.EventHeader,
	}

	data := etwimpl.GetUserData(e)

	/*
		for i := 0; i < int(e.UserDataLength); i++ {
			fmt.Printf(" %2x", data[i])
			if (i+1)%16 == 0 {
				fmt.Printf("\n")
			}
		}
		fmt.Printf("\n")
	*/
	sv.keyObject = regObjectPointer(data.GetUint64(0))
	sv.status = data.GetUint32(8)
	sv.dataType = data.GetUint32(12)
	sv.dataSize = data.GetUint32(16)
	var nextOffset int
	var thisNextOffset int
	sv.keyName, nextOffset, _, _ = data.ParseUnicodeString(20)
	if nextOffset == -1 {
		nextOffset = 22
	}
	sv.valueName, thisNextOffset, _, _ = data.ParseUnicodeString(nextOffset)
	if thisNextOffset == -1 {
		nextOffset += 2
	} else {
		nextOffset = thisNextOffset
	}

	sv.capturedDataSize = data.GetUint16(nextOffset)
	nextOffset += 2

	// make a copy of the data because the underlying buffer here belongs to etw
	sv.capturedData = data.Bytes(nextOffset, int(sv.capturedDataSize))
	nextOffset += int(sv.capturedDataSize)

	sv.previousDataType = data.GetUint32(nextOffset)
	nextOffset += 4

	sv.previousDataSize = data.GetUint32(nextOffset)
	nextOffset += 4

	sv.capturedPreviousDataSize = data.GetUint16(nextOffset)
	nextOffset += 2

	sv.previousData = data.Bytes(nextOffset, int(sv.capturedPreviousDataSize))

	if s, ok := wp.regPathResolver.Get(sv.keyObject); ok {
		sv.computedFullPath = s
	}

	return sv, nil
}

func (sv *setValueKeyArgs) String() string {
	var output strings.Builder

	output.WriteString("PID: " + strconv.Itoa(int(sv.ProcessID)) + ", ")
	output.WriteString("Status: " + strconv.Itoa(int(sv.status)) + " dataType: " + strconv.Itoa(int(sv.dataType)) + " dataSize " + strconv.Itoa(int(sv.dataSize)) + ", ")
	output.WriteString("KeyObject: " + strconv.FormatUint(uint64(sv.keyObject), 16) + ", ")
	output.WriteString("KeyName: " + sv.keyName + ", ")
	output.WriteString("CalueName: " + sv.valueName + ", ")
	output.WriteString("Computed path: " + sv.computedFullPath)

	//output.WriteString("  CapturedSize: " + strconv.Itoa(int(sv.capturedPreviousDataSize)) + " pvssize: " + strconv.Itoa(int(sv.previousDataSize)) + " capturedpvssize " + strconv.Itoa(int(sv.capturedPreviousDataSize)) + "\n")
	return output.String()

}
