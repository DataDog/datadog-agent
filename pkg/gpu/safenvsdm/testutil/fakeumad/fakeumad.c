// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Test-only fake libibumad.so.3 for NVSDM integration tests and fabric capture.
//
// Modes (selected via environment variables):
//   1. Recording mode (FAKEUMAD_RECORD_FILE=/path/to/out.log):
//      Forwards all calls to the real libibumad.so.3 (FAKEUMAD_REAL_LIB or
//      system default) and logs each umad_get_ca, umad_send, and umad_recv.
//   2. Replay mode (FAKEUMAD_FABRIC_FILE=/path/to/fabric.txt):
//      Answers umad_get_ca and directed-route SMP MAD queries (NodeInfo,
//      NodeDesc, PortInfo, SwitchInfo, and optional 0xff17) from the fabric
//      file without requiring /dev/infiniband or kernel modules.
//   3. Error injection (FAKEUMAD_ERROR=umad_init|mad_error):
//      Reproduces NVSDM error 13 (UMAD Init Error) or 15 (MAD Library Call Error).

#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define UMAD_CA_NAME_LEN 20
#define UMAD_CA_MAX_PORTS 10
#define IB_MAD_SIZE 256
#define MAX_PENDING 1024
#define MAX_NODES 256
#define MAX_PORTS 512

// Standard ABI-compatible umad structs (from rdma-core umad.h).
typedef struct umad_port {
    char ca_name[UMAD_CA_NAME_LEN];
    int portnum;
    unsigned base_lid;
    unsigned lmc;
    unsigned sm_lid;
    unsigned sm_sl;
    unsigned state;
    unsigned phys_state;
    unsigned rate;
    uint32_t capmask;
    uint64_t gid_prefix;
    uint64_t port_guid;
    unsigned pkeys_size;
    uint16_t *pkeys;
    char link_layer[UMAD_CA_NAME_LEN];
} umad_port_t;

typedef struct umad_ca {
    char ca_name[UMAD_CA_NAME_LEN];
    unsigned node_type;
    int numports;
    char fw_ver[20];
    char ca_type[40];
    char hw_ver[20];
    uint64_t node_guid;
    uint64_t system_guid;
    umad_port_t *ports[UMAD_CA_MAX_PORTS];
} umad_ca_t;

typedef struct ib_mad_addr {
    uint32_t qpn;
    uint32_t qkey;
    uint16_t lid;
    uint8_t sl;
    uint8_t path_bits;
    uint8_t grh_present;
    uint8_t gid_index;
    uint8_t hop_limit;
    uint8_t traffic_class;
    uint8_t gid[16];
    uint32_t flow_label;
    uint16_t pkey_index;
    uint8_t reserved[6];
} ib_mad_addr_t;

typedef struct ib_user_mad {
    uint32_t agent_id;
    uint32_t status;
    uint32_t timeout_ms;
    uint32_t retries;
    uint32_t length;
    ib_mad_addr_t addr;
    uint8_t data[0];
} ib_user_mad_t;

// Real library function pointers for recording mode.
static void *g_real_dl = NULL;
static FILE *g_rec_fp = NULL;
static int g_initialized = 0;

static int (*real_umad_init)(void);
static int (*real_umad_done)(void);
static int (*real_umad_get_ca)(const char *ca_name, umad_ca_t *ca);
static int (*real_umad_release_ca)(umad_ca_t *ca);
static int (*real_umad_open_port)(const char *ca_name, int portnum);
static int (*real_umad_close_port)(int portid);
static int (*real_umad_register)(int portid, int mgmt_class, int mgmt_version, uint8_t rmpp_version, uint32_t method_mask[4]);
static int (*real_umad_register_oui)(int portid, int mgmt_class, uint8_t rmpp_version, uint8_t oui[3], uint32_t method_mask[4]);
static int (*real_umad_unregister)(int portid, int agentid);
static int (*real_umad_send)(int portid, int agentid, void *umad, int length, int timeout_ms, int retries);
static int (*real_umad_recv)(int portid, void *umad, int *length, int timeout_ms);
static void *(*real_umad_get_mad)(void *umad);
static ib_mad_addr_t *(*real_umad_get_mad_addr)(void *umad);
static int (*real_umad_addr_dump)(ib_mad_addr_t *addr);
static int (*real_umad_size)(void);
static int (*real_umad_set_addr)(void *umad, int dlid, int dqp, int sl, int qkey);
static int (*real_umad_set_grh)(void *umad, void *mad_addr);
static int (*real_umad_set_pkey)(void *umad, int pkey_index);
static int (*real_umad_status)(void *umad);

// Replay state.
typedef struct {
    char ca_name[UMAD_CA_NAME_LEN];
    int numports;
    uint64_t node_guid;
    unsigned lid;
    unsigned sm_lid;
    unsigned state;
} fabric_ca_t;

typedef struct {
    char dr_path[128];
    uint8_t node_type;
    uint8_t num_ports;
    uint64_t node_guid;
    uint64_t port_guid;
    uint16_t dev_id;
    uint32_t vendor_id;
    char desc[64];
    int has_switch;
    uint16_t linear_fdb_cap;
    uint16_t switch_num_ports;
} fabric_node_t;

typedef struct {
    char dr_path[128];
    int port_num;
    uint16_t lid;
    uint8_t state;
    uint8_t phys_state;
    uint8_t link_width_active;
    uint8_t link_speed_active;
} fabric_port_t;

static fabric_ca_t g_ca;
static int g_has_ca = 0;
static fabric_node_t g_nodes[MAX_NODES];
static int g_num_nodes = 0;
static fabric_port_t g_ports[MAX_PORTS];
static int g_num_ports = 0;

typedef struct {
    int used;
    uint8_t resp[IB_MAD_SIZE];
    uint32_t status;
} pending_mad_t;

static pending_mad_t g_pending[MAX_PENDING];
static int g_pending_head = 0;
static int g_pending_tail = 0;

static void write_be16(uint8_t *p, uint16_t v) {
    p[0] = (uint8_t)(v >> 8);
    p[1] = (uint8_t)(v & 0xff);
}

static void write_be32(uint8_t *p, uint32_t v) {
    p[0] = (uint8_t)(v >> 24);
    p[1] = (uint8_t)(v >> 16);
    p[2] = (uint8_t)(v >> 8);
    p[3] = (uint8_t)(v & 0xff);
}

static void write_be64(uint8_t *p, uint64_t v) {
    for (int i = 0; i < 8; i++) {
        p[i] = (uint8_t)(v >> (56 - 8 * i));
    }
}

static uint16_t read_be16(const uint8_t *p) {
    return ((uint16_t)p[0] << 8) | (uint16_t)p[1];
}

static uint32_t read_be32(const uint8_t *p) {
    return ((uint32_t)p[0] << 24) | ((uint32_t)p[1] << 16) | ((uint32_t)p[2] << 8) | (uint32_t)p[3];
}

static void format_dr_path(const uint8_t *mad, char *out, size_t out_sz) {
    uint8_t hop_cnt = mad[7];
    if (hop_cnt == 0) {
        snprintf(out, out_sz, "0");
        return;
    }
    size_t pos = 0;
    for (uint8_t i = 0; i <= hop_cnt && i < 64; i++) {
        int n = snprintf(out + pos, out_sz - pos, "%s%u", i == 0 ? "" : ",", (unsigned)mad[128 + i]);
        if (n < 0 || (size_t)n >= out_sz - pos) break;
        pos += (size_t)n;
    }
}

static void load_fabric_file(const char *path) {
    FILE *fp = fopen(path, "r");
    if (!fp) return;
    g_has_ca = 0;
    g_num_nodes = 0;
    g_num_ports = 0;

    char line[512];
    while (fgets(line, sizeof(line), fp)) {
        if (line[0] == '#' || line[0] == '\n' || line[0] == '\r') continue;
        char kind[32];
        if (sscanf(line, "%31s", kind) != 1) continue;
        if (strcmp(kind, "ca") == 0) {
            sscanf(line, "ca %63s %d %lx %u %u %u",
                   g_ca.ca_name, &g_ca.numports, &g_ca.node_guid,
                   &g_ca.lid, &g_ca.sm_lid, &g_ca.state);
            g_has_ca = 1;
        } else if (strcmp(kind, "node") == 0 && g_num_nodes < MAX_NODES) {
            fabric_node_t *n = &g_nodes[g_num_nodes];
            memset(n, 0, sizeof(*n));
            unsigned nt = 0, np = 0, did = 0, vid = 0;
            if (sscanf(line, "node %127s %u %u %lx %lx %x %x %63[^\n]",
                       n->dr_path, &nt, &np, &n->node_guid, &n->port_guid,
                       &did, &vid, n->desc) >= 7) {
                n->node_type = (uint8_t)nt;
                n->num_ports = (uint8_t)np;
                n->dev_id = (uint16_t)did;
                n->vendor_id = (uint32_t)vid;
                g_num_nodes++;
            }
        } else if (strcmp(kind, "port") == 0 && g_num_ports < MAX_PORTS) {
            fabric_port_t *p = &g_ports[g_num_ports];
            memset(p, 0, sizeof(*p));
            unsigned lid = 0, st = 0, pst = 0, w = 0, sp = 0;
            if (sscanf(line, "port %127s %d %u %u %u %u %u",
                       p->dr_path, &p->port_num, &lid, &st, &pst, &w, &sp) >= 5) {
                p->lid = (uint16_t)lid;
                p->state = (uint8_t)st;
                p->phys_state = (uint8_t)pst;
                p->link_width_active = (uint8_t)w;
                p->link_speed_active = (uint8_t)sp;
                g_num_ports++;
            }
        } else if (strcmp(kind, "switch") == 0) {
            char dr[128];
            unsigned lfdb = 0, np = 0;
            if (sscanf(line, "switch %127s %u %u", dr, &lfdb, &np) == 3) {
                for (int i = 0; i < g_num_nodes; i++) {
                    if (strcmp(g_nodes[i].dr_path, dr) == 0) {
                        g_nodes[i].has_switch = 1;
                        g_nodes[i].linear_fdb_cap = (uint16_t)lfdb;
                        g_nodes[i].switch_num_ports = (uint16_t)np;
                    }
                }
            }
        }
    }
    fclose(fp);
}

static void init_recording_if_needed(void) {
    if (g_initialized) return;
    g_initialized = 1;

    const char *rec_path = getenv("FAKEUMAD_RECORD_FILE");
    if (rec_path && rec_path[0]) {
        g_rec_fp = fopen(rec_path, "a");
        const char *real_path = getenv("FAKEUMAD_REAL_LIB");
        if (!real_path || !real_path[0]) {
            real_path = "/usr/lib/x86_64-linux-gnu/libibumad.so.3";
        }
        g_real_dl = dlopen(real_path, RTLD_LAZY | RTLD_LOCAL);
        if (g_real_dl) {
            real_umad_init = dlsym(g_real_dl, "umad_init");
            real_umad_done = dlsym(g_real_dl, "umad_done");
            real_umad_get_ca = dlsym(g_real_dl, "umad_get_ca");
            real_umad_release_ca = dlsym(g_real_dl, "umad_release_ca");
            real_umad_open_port = dlsym(g_real_dl, "umad_open_port");
            real_umad_close_port = dlsym(g_real_dl, "umad_close_port");
            real_umad_register = dlsym(g_real_dl, "umad_register");
            real_umad_register_oui = dlsym(g_real_dl, "umad_register_oui");
            real_umad_unregister = dlsym(g_real_dl, "umad_unregister");
            real_umad_send = dlsym(g_real_dl, "umad_send");
            real_umad_recv = dlsym(g_real_dl, "umad_recv");
            real_umad_get_mad = dlsym(g_real_dl, "umad_get_mad");
            real_umad_get_mad_addr = dlsym(g_real_dl, "umad_get_mad_addr");
            real_umad_addr_dump = dlsym(g_real_dl, "umad_addr_dump");
            real_umad_size = dlsym(g_real_dl, "umad_size");
            real_umad_set_addr = dlsym(g_real_dl, "umad_set_addr");
            real_umad_set_grh = dlsym(g_real_dl, "umad_set_grh");
            real_umad_set_pkey = dlsym(g_real_dl, "umad_set_pkey");
            real_umad_status = dlsym(g_real_dl, "umad_status");
        }
        return;
    }

    const char *fab_path = getenv("FAKEUMAD_FABRIC_FILE");
    if (fab_path && fab_path[0]) {
        load_fabric_file(fab_path);
    }
}

static const fabric_node_t *find_node(const char *dr) {
    for (int i = 0; i < g_num_nodes; i++) {
        if (strcmp(g_nodes[i].dr_path, dr) == 0) return &g_nodes[i];
    }
    return NULL;
}

static const fabric_port_t *find_port(const char *dr, int port_num) {
    for (int i = 0; i < g_num_ports; i++) {
        if (strcmp(g_ports[i].dr_path, dr) == 0 && g_ports[i].port_num == port_num) {
            return &g_ports[i];
        }
    }
    return NULL;
}

int umad_init(void) {
    init_recording_if_needed();
    if (real_umad_init) return real_umad_init();
    const char *err = getenv("FAKEUMAD_ERROR");
    if (err && strcmp(err, "umad_init") == 0) return -1;
    return 0;
}

int umad_done(void) {
    if (real_umad_done) return real_umad_done();
    if (g_rec_fp) {
        fclose(g_rec_fp);
        g_rec_fp = NULL;
    }
    return 0;
}

int umad_get_ca(const char *ca_name, umad_ca_t *ca) {
    init_recording_if_needed();
    if (real_umad_get_ca) {
        int rc = real_umad_get_ca(ca_name, ca);
        if (g_rec_fp && rc == 0 && ca) {
            fprintf(g_rec_fp, "umad_get_ca %s numports=%d node_guid=0x%016lx\n",
                    ca->ca_name, ca->numports, (unsigned long)ca->node_guid);
            fflush(g_rec_fp);
        }
        return rc;
    }
    if (!g_has_ca || !ca) return -1;
    if (ca_name && strcmp(ca_name, g_ca.ca_name) != 0) return -1;
    memset(ca, 0, sizeof(*ca));
    snprintf(ca->ca_name, sizeof(ca->ca_name), "%s", g_ca.ca_name);
    ca->node_type = 1;
    ca->numports = g_ca.numports;
    ca->node_guid = g_ca.node_guid;
    ca->system_guid = g_ca.node_guid;
    for (int i = 1; i <= g_ca.numports && i < UMAD_CA_MAX_PORTS; i++) {
        umad_port_t *p = calloc(1, sizeof(umad_port_t));
        snprintf(p->ca_name, sizeof(p->ca_name), "%s", g_ca.ca_name);
        p->portnum = i;
        p->base_lid = g_ca.lid;
        p->sm_lid = g_ca.sm_lid;
        p->state = g_ca.state;
        p->port_guid = g_ca.node_guid;
        ca->ports[i] = p;
    }
    return 0;
}

int umad_release_ca(umad_ca_t *ca) {
    if (real_umad_release_ca) return real_umad_release_ca(ca);
    if (!ca) return 0;
    for (int i = 0; i < UMAD_CA_MAX_PORTS; i++) {
        free(ca->ports[i]);
        ca->ports[i] = NULL;
    }
    return 0;
}

int umad_open_port(const char *ca_name, int portnum) {
    init_recording_if_needed();
    if (real_umad_open_port) return real_umad_open_port(ca_name, portnum);
    const char *err = getenv("FAKEUMAD_ERROR");
    if (err && strcmp(err, "umad_init") == 0) return -1;
    if (!g_has_ca || (ca_name && strcmp(ca_name, g_ca.ca_name) != 0)) return -1;
    if (portnum < 1 || portnum > g_ca.numports) return -1;
    return 42;
}

int umad_close_port(int portid) {
    if (real_umad_close_port) return real_umad_close_port(portid);
    return 0;
}

int umad_register(int portid, int mgmt_class, int mgmt_version, uint8_t rmpp_version, uint32_t method_mask[4]) {
    if (real_umad_register) return real_umad_register(portid, mgmt_class, mgmt_version, rmpp_version, method_mask);
    return 1;
}

int umad_register_oui(int portid, int mgmt_class, uint8_t rmpp_version, uint8_t oui[3], uint32_t method_mask[4]) {
    if (real_umad_register_oui) return real_umad_register_oui(portid, mgmt_class, rmpp_version, oui, method_mask);
    return 1;
}

int umad_unregister(int portid, int agentid) {
    if (real_umad_unregister) return real_umad_unregister(portid, agentid);
    return 0;
}

int umad_size(void) {
    if (real_umad_size) return real_umad_size();
    return (int)sizeof(ib_user_mad_t);
}

void *umad_get_mad(void *umad) {
    if (real_umad_get_mad) return real_umad_get_mad(umad);
    return ((ib_user_mad_t *)umad)->data;
}

ib_mad_addr_t *umad_get_mad_addr(void *umad) {
    if (real_umad_get_mad_addr) return real_umad_get_mad_addr(umad);
    return &((ib_user_mad_t *)umad)->addr;
}

int umad_addr_dump(ib_mad_addr_t *addr) {
    if (real_umad_addr_dump) return real_umad_addr_dump(addr);
    return 0;
}

int umad_set_addr(void *umad, int dlid, int dqp, int sl, int qkey) {
    if (real_umad_set_addr) return real_umad_set_addr(umad, dlid, dqp, sl, qkey);
    ib_user_mad_t *u = (ib_user_mad_t *)umad;
    u->addr.lid = (uint16_t)dlid;
    u->addr.qpn = (uint32_t)dqp;
    u->addr.sl = (uint8_t)sl;
    u->addr.qkey = (uint32_t)qkey;
    return 0;
}

int umad_set_grh(void *umad, void *mad_addr) {
    if (real_umad_set_grh) return real_umad_set_grh(umad, mad_addr);
    return 0;
}

int umad_set_pkey(void *umad, int pkey_index) {
    if (real_umad_set_pkey) return real_umad_set_pkey(umad, pkey_index);
    ((ib_user_mad_t *)umad)->addr.pkey_index = (uint16_t)pkey_index;
    return 0;
}

int umad_status(void *umad) {
    if (real_umad_status) return real_umad_status(umad);
    return (int)((ib_user_mad_t *)umad)->status;
}

int umad_send(int portid, int agentid, void *umad, int length, int timeout_ms, int retries) {
    if (real_umad_send) {
        int rc = real_umad_send(portid, agentid, umad, length, timeout_ms, retries);
        if (g_rec_fp && umad) {
            const uint8_t *mad = ((const ib_user_mad_t *)umad)->data;
            char dr[128];
            format_dr_path(mad, dr, sizeof(dr));
            fprintf(g_rec_fp, "umad_send class=0x%02x attr=0x%04x mod=0x%08x dr=%s rc=%d\n",
                    mad[1], read_be16(mad + 16), read_be32(mad + 20), dr, rc);
            fflush(g_rec_fp);
        }
        return rc;
    }

    const uint8_t *req = ((const ib_user_mad_t *)umad)->data;
    uint16_t attr_id = read_be16(req + 16);
    uint32_t attr_mod = read_be32(req + 20);
    char dr[128];
    format_dr_path(req, dr, sizeof(dr));
    if (getenv("FAKEUMAD_DEBUG")) {
        fprintf(stderr, "FAKEUMAD umad_send class=0x%02x attr=0x%04x mod=0x%08x hop_cnt=%u dr=%s\n",
                req[1], attr_id, attr_mod, req[7], dr);
    }

    pending_mad_t *slot = &g_pending[g_pending_tail];
    g_pending_tail = (g_pending_tail + 1) % MAX_PENDING;
    slot->used = 1;
    memcpy(slot->resp, req, IB_MAD_SIZE);
    slot->resp[3] = 0x81; // GET_RESP
    slot->resp[4] = (req[1] == 0x81) ? 0x80 : 0x00; // D=1 for DR SMP response, status=0
    slot->resp[5] = 0;
    if (req[1] == 0x81) {
        slot->resp[6] = 0; // hop_ptr=0 when DR response returns to requester
    }
    slot->status = 0;

    uint8_t *payload = slot->resp + 64;
    const fabric_node_t *node = find_node(dr);
    if (!node) {
        slot->resp[4] = 0x00;
        slot->resp[5] = 0x0c; // invalid attribute/node
        slot->status = ETIMEDOUT;
        return 0;
    }

    if (attr_id == 0x0011) { // NodeInfo
        memset(payload, 0, 64);
        payload[0] = 1; // BaseVersion
        payload[1] = 1; // ClassVersion
        payload[2] = node->node_type;
        payload[3] = node->num_ports;
        write_be64(payload + 4, node->node_guid);  // SystemImageGUID
        write_be64(payload + 12, node->node_guid); // NodeGUID
        write_be64(payload + 20, node->port_guid); // PortGUID
        write_be16(payload + 30, node->dev_id);    // DeviceID
        // Byte 36 is LocalPortNum (1-based for CA/ports), bytes 37..39 are 24-bit VendorID.
        write_be32(payload + 36, ((uint32_t)1 << 24) | (node->vendor_id & 0x00ffffff));
    } else if (attr_id == 0x0010) { // NodeDesc
        memset(payload, 0, 64);
        snprintf((char *)payload, 64, "%s", node->desc);
    } else if (attr_id == 0x0015) { // PortInfo
        memset(payload, 0, 64);
        int pnum = (int)(attr_mod & 0xff);
        const fabric_port_t *p = find_port(dr, pnum);
        if (!p && pnum == 0) {
            p = find_port(dr, 1);
        }
        if (p) {
            write_be16(payload + 16, p->lid);
            // In IB PortInfo, LocalPortNum (byte 28) is the port that received the MAD
            // (for switches entered via port 1, LocalPortNum is 1 regardless of attr_mod).
            payload[28] = (node->node_type == 2) ? 1 : (uint8_t)p->port_num;
            payload[31] = p->link_width_active;
            payload[32] = (p->state & 0x0f);
            payload[33] = (uint8_t)((p->phys_state << 4) | 0x03);
            payload[35] = (uint8_t)((p->link_speed_active << 4) | p->link_speed_active);
        }
    } else if (attr_id == 0x0012 && node->has_switch) { // SwitchInfo
        memset(payload, 0, 64);
        write_be16(payload + 0, node->linear_fdb_cap);
        write_be16(payload + 6, node->switch_num_ports);
    } else {
        // Unsupported / 0xff17 vendor attribute: mark MAD status unsupported.
        slot->resp[5] = 0x0c;
    }
    return 0;
}

int umad_recv(int portid, void *umad, int *length, int timeout_ms) {
    if (real_umad_recv) {
        int rc = real_umad_recv(portid, umad, length, timeout_ms);
        if (g_rec_fp && umad && rc >= 0) {
            const ib_user_mad_t *u = (const ib_user_mad_t *)umad;
            const uint8_t *mad = u->data;
            fprintf(g_rec_fp, "umad_recv attr=0x%04x mod=0x%08x status=%u mad=",
                    read_be16(mad + 16), read_be32(mad + 20), u->status);
            for (int i = 0; i < IB_MAD_SIZE; i++) {
                fprintf(g_rec_fp, "%02x", mad[i]);
            }
            fprintf(g_rec_fp, "\n");
            fflush(g_rec_fp);
        }
        return rc;
    }

    const char *err = getenv("FAKEUMAD_ERROR");
    if (err && strcmp(err, "mad_error") == 0) {
        errno = ETIMEDOUT;
        return -1;
    }

    pending_mad_t *slot = &g_pending[g_pending_head];
    if (!slot->used) {
        errno = ETIMEDOUT;
        return -1;
    }
    g_pending_head = (g_pending_head + 1) % MAX_PENDING;
    slot->used = 0;

    ib_user_mad_t *u = (ib_user_mad_t *)umad;
    u->status = slot->status;
    u->length = IB_MAD_SIZE;
    memcpy(u->data, slot->resp, IB_MAD_SIZE);
    if (length) *length = IB_MAD_SIZE;
    return portid;
}
