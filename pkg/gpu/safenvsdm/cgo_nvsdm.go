// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package safenvsdm

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef uint32_t nvsdmRet_t;
typedef void* nvsdmDevice_t;
typedef void* nvsdmDeviceIter_t;
typedef void* nvsdmPort_t;
typedef void* nvsdmPortIter_t;

#define NVSDM_DESC_ARRAY_SIZE 65
#define NVSDM_STRUCT_VERSION_V1(t) ((1U << 24) | (uint32_t)sizeof(t))

typedef struct {
    uint32_t version;
    int32_t portState;
    int32_t portPhysState;
    uint32_t linkWidthActive;
    uint32_t linkWidthEnabled;
    uint32_t linkWidthSupported;
    uint32_t linkSpeedSupported;
    uint32_t linkSpeedActive;
    uint32_t linkSpeedEnabled;
    uint32_t linkSpeedExtActive;
    uint32_t fdr10;
} nvsdmPortInfo_v1_t;

typedef struct {
    unsigned version;
    uint16_t domain;
    uint16_t bus;
    uint16_t dev;
    uint16_t func;
} nvsdmPCIInfo_v1_t;

typedef struct {
    unsigned version;
    uint32_t majorVersion;
    uint32_t minorVersion;
    uint32_t patchVersion;
} nvsdmVersionInfo_v1_t;

typedef struct {
    void *dl;
    nvsdmRet_t (*nvsdmInitialize)(void);
    nvsdmRet_t (*nvsdmFinalize)(void);
    nvsdmRet_t (*nvsdmDiscoverTopology)(char *srcCA, int srcPort);
    nvsdmRet_t (*nvsdmGetAllDevices)(nvsdmDeviceIter_t *iter);
    nvsdmRet_t (*nvsdmGetNextDevice)(nvsdmDeviceIter_t iter, nvsdmDevice_t *device);
    nvsdmRet_t (*nvsdmDeviceGetType)(nvsdmDevice_t device, unsigned int *type);
    nvsdmRet_t (*nvsdmDeviceGetGUID)(nvsdmDevice_t device, uint64_t *guid);
    nvsdmRet_t (*nvsdmDeviceGetLID)(nvsdmDevice_t device, uint16_t *lid);
    nvsdmRet_t (*nvsdmDeviceGetDevID)(nvsdmDevice_t device, uint16_t *devID);
    nvsdmRet_t (*nvsdmDeviceGetVendorID)(nvsdmDevice_t device, uint32_t *vendorID);
    nvsdmRet_t (*nvsdmDeviceGetName)(nvsdmDevice_t device, char *str, unsigned int strSize);
    nvsdmRet_t (*nvsdmDeviceGetFirmwareVersion)(nvsdmDevice_t device, nvsdmVersionInfo_v1_t *version);
    nvsdmRet_t (*nvsdmDeviceGetPCIInfo)(nvsdmDevice_t device, nvsdmPCIInfo_v1_t *info);
    nvsdmRet_t (*nvsdmDeviceGetPorts)(nvsdmDevice_t device, nvsdmPortIter_t *iter);
    nvsdmRet_t (*nvsdmGetNextPort)(nvsdmPortIter_t iter, nvsdmPort_t *port);
    nvsdmRet_t (*nvsdmPortGetNum)(nvsdmPort_t port, unsigned int *num);
    nvsdmRet_t (*nvsdmPortGetLocalNum)(nvsdmPort_t port, unsigned int *localNum);
    nvsdmRet_t (*nvsdmPortGetGUID)(nvsdmPort_t port, uint64_t *guid);
    nvsdmRet_t (*nvsdmPortGetLID)(nvsdmPort_t port, uint16_t *lid);
    nvsdmRet_t (*nvsdmPortGetInfo)(nvsdmPort_t port, nvsdmPortInfo_v1_t *info);
    nvsdmRet_t (*nvsdmPortGetRemote)(nvsdmPort_t port, nvsdmPort_t *remote);
    nvsdmRet_t (*nvsdmPortGetDevice)(nvsdmPort_t port, nvsdmDevice_t *device);
    const char *(*nvsdmGetErrorString)(nvsdmRet_t ret);
} nvsdm_funcs_t;

static void *nvsdm_dlopen(const char *path, char **err_out) {
    dlerror();
    void *h = dlopen(path, RTLD_LAZY | RTLD_LOCAL);
    if (!h && err_out) {
        const char *e = dlerror();
        if (e) {
            *err_out = strdup(e);
        }
    }
    return h;
}

static void *nvsdm_dlsym(void *dl, const char *name) {
    dlerror();
    return dlsym(dl, name);
}

static void *nvsdm_dlopen_global_if_unloaded(const char *soname, const char *fullpath) {
    dlerror();
    if (dlopen(soname, RTLD_LAZY | RTLD_NOLOAD)) {
        return NULL;
    }
    return dlopen(fullpath, RTLD_LAZY | RTLD_GLOBAL);
}

static void nvsdm_dlclose(void *dl) {
    if (dl) {
        dlclose(dl);
    }
}

static nvsdmRet_t call_init(nvsdm_funcs_t *f) { return f->nvsdmInitialize(); }
static nvsdmRet_t call_finalize(nvsdm_funcs_t *f) { return f->nvsdmFinalize(); }
static nvsdmRet_t call_discover(nvsdm_funcs_t *f, char *ca, int port) { return f->nvsdmDiscoverTopology(ca, port); }
static nvsdmRet_t call_get_all_devices(nvsdm_funcs_t *f, nvsdmDeviceIter_t *iter) { return f->nvsdmGetAllDevices(iter); }
static nvsdmRet_t call_get_next_device(nvsdm_funcs_t *f, nvsdmDeviceIter_t iter, nvsdmDevice_t *dev) { return f->nvsdmGetNextDevice(iter, dev); }
static nvsdmRet_t call_dev_get_type(nvsdm_funcs_t *f, nvsdmDevice_t dev, unsigned int *t) { return f->nvsdmDeviceGetType(dev, t); }
static nvsdmRet_t call_dev_get_guid(nvsdm_funcs_t *f, nvsdmDevice_t dev, uint64_t *g) { return f->nvsdmDeviceGetGUID(dev, g); }
static nvsdmRet_t call_dev_get_lid(nvsdm_funcs_t *f, nvsdmDevice_t dev, uint16_t *l) { return f->nvsdmDeviceGetLID(dev, l); }
static nvsdmRet_t call_dev_get_devid(nvsdm_funcs_t *f, nvsdmDevice_t dev, uint16_t *d) { return f->nvsdmDeviceGetDevID(dev, d); }
static nvsdmRet_t call_dev_get_vendorid(nvsdm_funcs_t *f, nvsdmDevice_t dev, uint32_t *v) { return f->nvsdmDeviceGetVendorID(dev, v); }
static nvsdmRet_t call_dev_get_name(nvsdm_funcs_t *f, nvsdmDevice_t dev, char *s, unsigned int sz) { return f->nvsdmDeviceGetName(dev, s, sz); }
static nvsdmRet_t call_dev_get_fw(nvsdm_funcs_t *f, nvsdmDevice_t dev, nvsdmVersionInfo_v1_t *v) {
    v->version = NVSDM_STRUCT_VERSION_V1(nvsdmVersionInfo_v1_t);
    return f->nvsdmDeviceGetFirmwareVersion(dev, v);
}
static nvsdmRet_t call_dev_get_pci(nvsdm_funcs_t *f, nvsdmDevice_t dev, nvsdmPCIInfo_v1_t *p) {
    p->version = NVSDM_STRUCT_VERSION_V1(nvsdmPCIInfo_v1_t);
    return f->nvsdmDeviceGetPCIInfo(dev, p);
}
static nvsdmRet_t call_dev_get_ports(nvsdm_funcs_t *f, nvsdmDevice_t dev, nvsdmPortIter_t *iter) { return f->nvsdmDeviceGetPorts(dev, iter); }
static nvsdmRet_t call_get_next_port(nvsdm_funcs_t *f, nvsdmPortIter_t iter, nvsdmPort_t *port) { return f->nvsdmGetNextPort(iter, port); }
static nvsdmRet_t call_port_get_num(nvsdm_funcs_t *f, nvsdmPort_t port, unsigned int *n) { return f->nvsdmPortGetNum(port, n); }
static nvsdmRet_t call_port_get_local_num(nvsdm_funcs_t *f, nvsdmPort_t port, unsigned int *n) { return f->nvsdmPortGetLocalNum(port, n); }
static nvsdmRet_t call_port_get_guid(nvsdm_funcs_t *f, nvsdmPort_t port, uint64_t *g) { return f->nvsdmPortGetGUID(port, g); }
static nvsdmRet_t call_port_get_lid(nvsdm_funcs_t *f, nvsdmPort_t port, uint16_t *l) { return f->nvsdmPortGetLID(port, l); }
static nvsdmRet_t call_port_get_info(nvsdm_funcs_t *f, nvsdmPort_t port, nvsdmPortInfo_v1_t *info) {
    info->version = NVSDM_STRUCT_VERSION_V1(nvsdmPortInfo_v1_t);
    return f->nvsdmPortGetInfo(port, info);
}
static nvsdmRet_t call_port_get_remote(nvsdm_funcs_t *f, nvsdmPort_t port, nvsdmPort_t *remote) { return f->nvsdmPortGetRemote(port, remote); }
static nvsdmRet_t call_port_get_device(nvsdm_funcs_t *f, nvsdmPort_t port, nvsdmDevice_t *dev) { return f->nvsdmPortGetDevice(port, dev); }
static const char *call_get_error_string(nvsdm_funcs_t *f, nvsdmRet_t ret) {
    if (!f->nvsdmGetErrorString) return NULL;
    return f->nvsdmGetErrorString(ret);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"
)

type cgoHandle struct {
	funcs *C.nvsdm_funcs_t
}

func (h *cgoHandle) initialize() error {
	return h.errFromRet("nvsdmInitialize", C.call_init(h.funcs))
}

func (h *cgoHandle) finalize() error {
	return h.errFromRet("nvsdmFinalize", C.call_finalize(h.funcs))
}

func (h *cgoHandle) discoverTopology(srcCA string, srcPort int) error {
	cca := C.CString(srcCA)
	defer C.free(unsafe.Pointer(cca))
	return h.errFromRet("nvsdmDiscoverTopology", C.call_discover(h.funcs, cca, C.int(srcPort)))
}

func (h *cgoHandle) getAllDevices() ([]unsafe.Pointer, error) {
	var iter C.nvsdmDeviceIter_t
	if err := h.errFromRet("nvsdmGetAllDevices", C.call_get_all_devices(h.funcs, &iter)); err != nil {
		return nil, err
	}
	var out []unsafe.Pointer
	for {
		var dev C.nvsdmDevice_t
		if err := h.errFromRet("nvsdmGetNextDevice", C.call_get_next_device(h.funcs, iter, &dev)); err != nil {
			return nil, err
		}
		if dev == nil {
			break
		}
		out = append(out, unsafe.Pointer(dev))
	}
	return out, nil
}

func (h *cgoHandle) devGetType(dev unsafe.Pointer) (DeviceType, error) {
	var t C.uint
	if err := h.errFromRet("nvsdmDeviceGetType", C.call_dev_get_type(h.funcs, C.nvsdmDevice_t(dev), &t)); err != nil {
		return DevTypeNone, err
	}
	return DeviceType(t), nil
}

func (h *cgoHandle) devGetGUID(dev unsafe.Pointer) (uint64, error) {
	var g C.uint64_t
	if err := h.errFromRet("nvsdmDeviceGetGUID", C.call_dev_get_guid(h.funcs, C.nvsdmDevice_t(dev), &g)); err != nil {
		return 0, err
	}
	return uint64(g), nil
}

func (h *cgoHandle) devGetLID(dev unsafe.Pointer) (uint16, error) {
	var l C.uint16_t
	if err := h.errFromRet("nvsdmDeviceGetLID", C.call_dev_get_lid(h.funcs, C.nvsdmDevice_t(dev), &l)); err != nil {
		return 0, err
	}
	return uint16(l), nil
}

func (h *cgoHandle) devGetDevID(dev unsafe.Pointer) (uint16, error) {
	var d C.uint16_t
	if err := h.errFromRet("nvsdmDeviceGetDevID", C.call_dev_get_devid(h.funcs, C.nvsdmDevice_t(dev), &d)); err != nil {
		return 0, err
	}
	return uint16(d), nil
}

func (h *cgoHandle) devGetVendorID(dev unsafe.Pointer) (uint32, error) {
	var v C.uint32_t
	if err := h.errFromRet("nvsdmDeviceGetVendorID", C.call_dev_get_vendorid(h.funcs, C.nvsdmDevice_t(dev), &v)); err != nil {
		return 0, err
	}
	return uint32(v), nil
}

func (h *cgoHandle) devGetName(dev unsafe.Pointer) (string, error) {
	var buf [65]C.char
	if err := h.errFromRet("nvsdmDeviceGetName", C.call_dev_get_name(h.funcs, C.nvsdmDevice_t(dev), &buf[0], C.uint(len(buf)))); err != nil {
		return "", err
	}
	return C.GoString(&buf[0]), nil
}

func (h *cgoHandle) devGetFirmwareVersion(dev unsafe.Pointer) (VersionInfo, error) {
	var v C.nvsdmVersionInfo_v1_t
	if err := h.errFromRet("nvsdmDeviceGetFirmwareVersion", C.call_dev_get_fw(h.funcs, C.nvsdmDevice_t(dev), &v)); err != nil {
		return VersionInfo{}, err
	}
	return VersionInfo{Major: uint32(v.majorVersion), Minor: uint32(v.minorVersion), Patch: uint32(v.patchVersion)}, nil
}

func (h *cgoHandle) devGetPCIInfo(dev unsafe.Pointer) (PCIInfo, error) {
	var p C.nvsdmPCIInfo_v1_t
	if err := h.errFromRet("nvsdmDeviceGetPCIInfo", C.call_dev_get_pci(h.funcs, C.nvsdmDevice_t(dev), &p)); err != nil {
		return PCIInfo{}, err
	}
	return PCIInfo{Domain: uint16(p.domain), Bus: uint16(p.bus), Dev: uint16(p.dev), Func: uint16(p._func)}, nil
}

func (h *cgoHandle) devGetPorts(dev unsafe.Pointer) ([]unsafe.Pointer, error) {
	var iter C.nvsdmPortIter_t
	if err := h.errFromRet("nvsdmDeviceGetPorts", C.call_dev_get_ports(h.funcs, C.nvsdmDevice_t(dev), &iter)); err != nil {
		return nil, err
	}
	var out []unsafe.Pointer
	for {
		var p C.nvsdmPort_t
		if err := h.errFromRet("nvsdmGetNextPort", C.call_get_next_port(h.funcs, iter, &p)); err != nil {
			return nil, err
		}
		if p == nil {
			break
		}
		out = append(out, unsafe.Pointer(p))
	}
	return out, nil
}

func (h *cgoHandle) portGetNum(port unsafe.Pointer) (uint32, error) {
	var n C.uint
	if err := h.errFromRet("nvsdmPortGetNum", C.call_port_get_num(h.funcs, C.nvsdmPort_t(port), &n)); err != nil {
		return 0, err
	}
	return uint32(n), nil
}

func (h *cgoHandle) portGetLocalNum(port unsafe.Pointer) (uint32, error) {
	var n C.uint
	if err := h.errFromRet("nvsdmPortGetLocalNum", C.call_port_get_local_num(h.funcs, C.nvsdmPort_t(port), &n)); err != nil {
		return 0, err
	}
	return uint32(n), nil
}

func (h *cgoHandle) portGetGUID(port unsafe.Pointer) (uint64, error) {
	var g C.uint64_t
	if err := h.errFromRet("nvsdmPortGetGUID", C.call_port_get_guid(h.funcs, C.nvsdmPort_t(port), &g)); err != nil {
		return 0, err
	}
	return uint64(g), nil
}

func (h *cgoHandle) portGetLID(port unsafe.Pointer) (uint16, error) {
	var l C.uint16_t
	if err := h.errFromRet("nvsdmPortGetLID", C.call_port_get_lid(h.funcs, C.nvsdmPort_t(port), &l)); err != nil {
		return 0, err
	}
	return uint16(l), nil
}

func (h *cgoHandle) portGetInfo(port unsafe.Pointer) (PortInfo, error) {
	var info C.nvsdmPortInfo_v1_t
	if err := h.errFromRet("nvsdmPortGetInfo", C.call_port_get_info(h.funcs, C.nvsdmPort_t(port), &info)); err != nil {
		return PortInfo{}, err
	}
	return PortInfo{
		PortState:          PortState(info.portState),
		PortPhysState:      PortState(info.portPhysState),
		LinkWidthActive:    uint32(info.linkWidthActive),
		LinkWidthEnabled:   uint32(info.linkWidthEnabled),
		LinkWidthSupported: uint32(info.linkWidthSupported),
		LinkSpeedSupported: uint32(info.linkSpeedSupported),
		LinkSpeedActive:    uint32(info.linkSpeedActive),
		LinkSpeedEnabled:   uint32(info.linkSpeedEnabled),
		LinkSpeedExtActive: uint32(info.linkSpeedExtActive),
		FDR10:              uint32(info.fdr10),
	}, nil
}

func (h *cgoHandle) portGetRemote(port unsafe.Pointer) (unsafe.Pointer, error) {
	var remote C.nvsdmPort_t
	if err := h.errFromRet("nvsdmPortGetRemote", C.call_port_get_remote(h.funcs, C.nvsdmPort_t(port), &remote)); err != nil {
		return nil, err
	}
	return unsafe.Pointer(remote), nil
}

func (h *cgoHandle) portGetDevice(port unsafe.Pointer) (unsafe.Pointer, error) {
	var dev C.nvsdmDevice_t
	if err := h.errFromRet("nvsdmPortGetDevice", C.call_port_get_device(h.funcs, C.nvsdmPort_t(port), &dev)); err != nil {
		return nil, err
	}
	if dev == nil {
		return nil, errors.New("nvsdmPortGetDevice returned nil device")
	}
	return unsafe.Pointer(dev), nil
}

func openCGOLib(paths []string) (*cgoHandle, map[string]bool, error) {
	var dl unsafe.Pointer
	var loadedPath string
	var lastErr string
	for _, p := range paths {
		cp := C.CString(p)
		var cerr *C.char
		dl = C.nvsdm_dlopen(cp, &cerr)
		C.free(unsafe.Pointer(cp))
		if dl != nil {
			loadedPath = p
			break
		}
		if cerr != nil {
			lastErr = C.GoString(cerr)
			C.free(unsafe.Pointer(cerr))
		}
	}
	if dl == nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrLibraryLoad, lastErr)
	}

	// libnvsdm dlopens libibumad.so.3 and libibmad.so.5 by bare soname.
	// When libnvsdm is loaded from a driver root (e.g. /run/nvidia/driver/...),
	// pre-load any sibling copies next to it with RTLD_GLOBAL if not already
	// loaded in the process.
	if filepath.IsAbs(loadedPath) {
		dir := filepath.Dir(loadedPath)
		for _, soname := range []string{"libibumad.so.3", "libibmad.so.5"} {
			candidate := filepath.Join(dir, soname)
			if _, err := os.Stat(candidate); err == nil {
				cs := C.CString(soname)
				cc := C.CString(candidate)
				C.nvsdm_dlopen_global_if_unloaded(cs, cc)
				C.free(unsafe.Pointer(cs))
				C.free(unsafe.Pointer(cc))
			}
		}
	}

	funcs := (*C.nvsdm_funcs_t)(C.calloc(1, C.sizeof_nvsdm_funcs_t))
	funcs.dl = dl
	syms := make(map[string]bool)

	lookup := func(name string) unsafe.Pointer {
		cname := C.CString(name)
		ptr := C.nvsdm_dlsym(dl, cname)
		C.free(unsafe.Pointer(cname))
		syms[name] = ptr != nil
		return ptr
	}

	// Critical symbols
	funcs.nvsdmInitialize = (*[0]byte)(lookup("nvsdmInitialize"))
	funcs.nvsdmFinalize = (*[0]byte)(lookup("nvsdmFinalize"))
	funcs.nvsdmDiscoverTopology = (*[0]byte)(lookup("nvsdmDiscoverTopology"))
	funcs.nvsdmGetAllDevices = (*[0]byte)(lookup("nvsdmGetAllDevices"))
	funcs.nvsdmGetNextDevice = (*[0]byte)(lookup("nvsdmGetNextDevice"))
	funcs.nvsdmDeviceGetType = (*[0]byte)(lookup("nvsdmDeviceGetType"))
	funcs.nvsdmDeviceGetGUID = (*[0]byte)(lookup("nvsdmDeviceGetGUID"))
	funcs.nvsdmDeviceGetPorts = (*[0]byte)(lookup("nvsdmDeviceGetPorts"))
	funcs.nvsdmGetNextPort = (*[0]byte)(lookup("nvsdmGetNextPort"))
	funcs.nvsdmPortGetNum = (*[0]byte)(lookup("nvsdmPortGetNum"))
	funcs.nvsdmPortGetRemote = (*[0]byte)(lookup("nvsdmPortGetRemote"))
	funcs.nvsdmPortGetDevice = (*[0]byte)(lookup("nvsdmPortGetDevice"))

	for _, name := range criticalSymbols {
		if !syms[name] {
			C.nvsdm_dlclose(dl)
			C.free(unsafe.Pointer(funcs))
			return nil, nil, fmt.Errorf("%w: missing critical symbol %s", ErrLibraryLoad, name)
		}
	}

	// Non-critical symbols
	funcs.nvsdmDeviceGetLID = (*[0]byte)(lookup("nvsdmDeviceGetLID"))
	funcs.nvsdmDeviceGetDevID = (*[0]byte)(lookup("nvsdmDeviceGetDevID"))
	funcs.nvsdmDeviceGetVendorID = (*[0]byte)(lookup("nvsdmDeviceGetVendorID"))
	funcs.nvsdmDeviceGetName = (*[0]byte)(lookup("nvsdmDeviceGetName"))
	funcs.nvsdmDeviceGetFirmwareVersion = (*[0]byte)(lookup("nvsdmDeviceGetFirmwareVersion"))
	funcs.nvsdmDeviceGetPCIInfo = (*[0]byte)(lookup("nvsdmDeviceGetPCIInfo"))
	funcs.nvsdmPortGetLocalNum = (*[0]byte)(lookup("nvsdmPortGetLocalNum"))
	funcs.nvsdmPortGetGUID = (*[0]byte)(lookup("nvsdmPortGetGUID"))
	funcs.nvsdmPortGetLID = (*[0]byte)(lookup("nvsdmPortGetLID"))
	funcs.nvsdmPortGetInfo = (*[0]byte)(lookup("nvsdmPortGetInfo"))
	funcs.nvsdmGetErrorString = (*[0]byte)(lookup("nvsdmGetErrorString"))

	return &cgoHandle{funcs: funcs}, syms, nil
}

func (h *cgoHandle) close() {
	if h.funcs != nil {
		C.nvsdm_dlclose(h.funcs.dl)
		C.free(unsafe.Pointer(h.funcs))
		h.funcs = nil
	}
}

func (h *cgoHandle) errFromRet(op string, ret C.nvsdmRet_t) error {
	if Return(ret) == Success {
		return nil
	}
	var msg string
	if cmsg := C.call_get_error_string(h.funcs, ret); cmsg != nil {
		msg = C.GoString(cmsg)
	}
	return &NVSDMError{
		Op:   op,
		Code: Return(ret),
		Msg:  msg,
	}
}
