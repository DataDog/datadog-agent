#ifndef __TLS_CERTS_MAPS_H
#define __TLS_CERTS_MAPS_H

#include "map-defs.h"
#include "tls-certs-types.h"

BPF_HASH_MAP(ssl_certs_statem_args, __u64, void *, 1)
BPF_HASH_MAP(ssl_certs_i2d_X509_args, __u64, i2d_X509_args_t, 1)
// Nesting depth of the functions a thread is in that decode certificates which are not the peer's,
// such as trust store and certificate file loads. d2i_X509 is ignored inside them.
BPF_HASH_MAP(ssl_certs_not_peer_depth, __u64, __u32, 1)

// flights this process sent
BPF_HASH_MAP(ssl_handshake_state, ssl_handshake_key_t, ssl_handshake_state_t, 1)
BPF_HASH_MAP(ssl_cert_info, cert_id_t, cert_item_t, 1)
// when each flight in ssl_cert_info was last published or seen by userspace, so that userspace
// keeps a flight alive without writing it
BPF_HASH_MAP(ssl_cert_last_seen, cert_id_t, __u64, 1)

// Flights this process received have their own maps, so peers sending many certificates can't crowd
// out the ones this host sends.
BPF_HASH_MAP(ssl_peer_handshake_state, ssl_handshake_key_t, ssl_handshake_state_t, 1)
BPF_HASH_MAP(ssl_peer_cert_info, cert_id_t, cert_item_t, 1)
BPF_HASH_MAP(ssl_peer_cert_last_seen, cert_id_t, __u64, 1)

// Kernels before 4.7 do not know about per-cpu array maps. Cert collection needs 5.4+,
// so the placeholder array below is never used.
#if defined(COMPILE_PREBUILT) || defined(COMPILE_CORE) || (defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE >= KERNEL_VERSION(4, 7, 0))
BPF_PERCPU_ARRAY_MAP(ssl_cert_scratch, ssl_cert_scratch_t, 1)
#else
BPF_ARRAY_MAP(ssl_cert_scratch, __u8, 1)
#endif


#endif //__TLS_CERTS_MAPS_H
