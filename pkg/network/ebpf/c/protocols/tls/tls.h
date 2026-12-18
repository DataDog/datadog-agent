#ifndef __TLS_H
#define __TLS_H

#include "tracer/tracer.h"
#include "tracer/telemetry.h"

// TLS version constants (SSL 3.0 is deprecated, included for completeness)
#define SSL_VERSION30 0x0300
#define TLS_VERSION10 0x0301
#define TLS_VERSION11 0x0302
#define TLS_VERSION12 0x0303
#define TLS_VERSION13 0x0304

// TLS Content Types (https://www.rfc-editor.org/rfc/rfc5246#page-19 6.2. Record Layer)
#define TLS_HANDSHAKE          0x16
#define TLS_APPLICATION_DATA   0x17
#define TLS_CHANGE_CIPHER_SPEC 0x14
#define TLS_ALERT              0x15

// An alert record holds level(1) and description(1). Encrypted alerts are longer.
#define TLS_ALERT_LENGTH      2
#define TLS_ALERT_LEVEL_FATAL 2
// A ChangeCipherSpec record holds a single byte
#define TLS_CHANGE_CIPHER_SPEC_LENGTH 1

// TLS Handshake Types
#define TLS_HANDSHAKE_CLIENT_HELLO 0x01
#define TLS_HANDSHAKE_SERVER_HELLO 0x02

// Bitmask constants for offered versions, mirrored in pkg/network/protocols/tls/tags.go
#define TLS_VERSION10_BIT 1 << 0
#define TLS_VERSION11_BIT 1 << 1
#define TLS_VERSION12_BIT 1 << 2
#define TLS_VERSION13_BIT 1 << 3
#define SSL_VERSION30_BIT 1 << 4

// Maximum number of extensions to walk when looking for SUPPORTED_VERSIONS_EXTENSION, SUPPORTED_GROUPS_EXTENSION and
// KEY_SHARE_EXTENSION.
// Browsers shuffle their extensions and add GREASE and padding entries, so supported_versions can come well after
// the sixteenth.
#define MAX_EXTENSIONS 32
// The supported_versions extension for TLS 1.3 is described in RFC 8446 Section 4.2.1
#define SUPPORTED_VERSIONS_EXTENSION 0x002B
// The key_share extension for TLS 1.3 is described in RFC 8446 Section 4.2.8
#define KEY_SHARE_EXTENSION 0x0033
// The supported_groups extension is described in RFC 8446 Section 4.2.7
#define SUPPORTED_GROUPS_EXTENSION 0x000A

// Post-quantum and hybrid NamedGroup code points (IANA TLS Supported Groups registry)
#define TLS_GROUP_MLKEM512                0x0200
#define TLS_GROUP_MLKEM768                0x0201
#define TLS_GROUP_MLKEM1024               0x0202
#define TLS_GROUP_SECP256R1_MLKEM768      0x11EB
#define TLS_GROUP_X25519_MLKEM768         0x11EC
#define TLS_GROUP_SECP384R1_MLKEM1024     0x11ED
#define TLS_GROUP_X25519_KYBER768_DRAFT00 0x6399

// Bits of tls_info_t.offered_pq_groups, one per group above. They must match pkg/network/protocols/tls. Each run of
// consecutive code points maps to consecutive bits, so that tls_pq_group_bit needs no lookup table.
#define TLS_PQ_GROUP_SECP256R1_MLKEM768_BIT      (1 << 0)
#define TLS_PQ_GROUP_X25519_MLKEM768_BIT         (1 << 1)
#define TLS_PQ_GROUP_SECP384R1_MLKEM1024_BIT     (1 << 2)
#define TLS_PQ_GROUP_MLKEM512_BIT                (1 << 3)
#define TLS_PQ_GROUP_MLKEM768_BIT                (1 << 4)
#define TLS_PQ_GROUP_MLKEM1024_BIT               (1 << 5)
#define TLS_PQ_GROUP_X25519_KYBER768_DRAFT00_BIT (1 << 6)

// Maximum TLS record payload size (16 KB)
#define TLS_MAX_PAYLOAD_LENGTH (1 << 14)
// Maximum length of an encrypted record: up to 2048 bytes of padding and MAC on top of the plaintext limit (RFC 5246
// Section 6.2.3)
#define TLS_MAX_CIPHERTEXT_LENGTH (TLS_MAX_PAYLOAD_LENGTH + 2048)

// The following field lengths and message formats are defined by the TLS specifications
// For TLS 1.2 (and earlier) see:
// RFC 5246 - The Transport Layer Security (TLS) Protocol Version 1.2
// https://tools.ietf.org/html/rfc5246
// Particularly Section 7.4 details handshake messages and their fields, and Section 6.2.1
// covers the TLS record layer.
// For TLS 1.3, see:
// RFC 8446 - The Transport Layer Security (TLS) Protocol Version 1.3
// https://tools.ietf.org/html/rfc8446
// Many handshake structures are similar, but some extensions (like supported_versions) are defined here
#define TLS_HANDSHAKE_LENGTH          3  // Handshake length is 3 bytes (RFC 5246 Section 7.4)
#define TLS_HELLO_MESSAGE_HEADER_SIZE 4  // handshake_type(1) + length(3)
#define RANDOM_LENGTH                 32 // Random field length in Client/Server Hello (RFC 5246 Section 7.4.1.2)
#define PROTOCOL_VERSION_LENGTH       2  // Protocol version field is 2 bytes (RFC 5246 Section 6.2.1)
#define SESSION_ID_LENGTH             1  // Session ID length field is 1 byte (RFC 5246 Section 7.4.1.2)
#define CIPHER_SUITES_LENGTH          2  // Cipher Suites length field is 2 bytes (RFC 5246 Section 7.4.1.2)
#define COMPRESSION_METHODS_LENGTH    1  // Compression Methods length field is 1 byte (RFC 5246 Section 7.4.1.2)
#define EXTENSION_TYPE_LENGTH         2  // Extension Type field is 2 bytes (RFC 5246 Section 7.4.1.4)
#define EXTENSION_LENGTH_FIELD        2  // Extension Length field is 2 bytes (RFC 5246 Section 7.4.1.4)
#define NAMED_GROUP_LENGTH            2  // NamedGroup field is 2 bytes (RFC 8446 Section 4.2.7)

// For single-byte fields (list lengths, etc.)
#define SINGLE_BYTE_LENGTH           1

// Minimum extension header length = Extension Type (2 bytes) + Extension Length (2 bytes) = 4 bytes
#define MIN_EXTENSION_HEADER_LENGTH (EXTENSION_TYPE_LENGTH + EXTENSION_LENGTH_FIELD)

// Maximum number of supported_versions entries we unroll for: the four TLS versions plus GREASE values and
// draft versions that some clients still offer.
#define MAX_SUPPORTED_VERSIONS 8

// Maximum number of supported_groups entries we unroll for. Clients list about ten groups, GREASE included, with
// their preferred ones, post-quantum groups among them, first.
#define MAX_SUPPORTED_GROUPS 16

// The session_id of a Client/Server Hello is at most 32 bytes (RFC 5246 Section 7.4.1.2)
#define MAX_SESSION_ID_LENGTH 32

// Smallest hello body we accept: version(2) + random(32) + session_id_length(1) + cipher suite(s) length or
// cipher_suite (2) + compression methods length or compression_method (1)
#define TLS_MIN_HELLO_LENGTH (PROTOCOL_VERSION_LENGTH + RANDOM_LENGTH + SESSION_ID_LENGTH + CIPHER_SUITES_LENGTH + COMPRESSION_METHODS_LENGTH)

// TLS record layer header structure (RFC 5246)
typedef struct {
    __u8 content_type;
    __u16 version;
    __u16 length;
} __attribute__((packed)) tls_record_header_t;

// Checks if the TLS version is valid: SSL 3.0 through TLS 1.3. SSL 2.0 (0x0002) has its own record format, so a TLS
// record never carries it. Accepting other values, such as 0x0200, a little-endian 2 that is common in binary data,
// would let plaintext pass as TLS.
static __always_inline bool is_valid_tls_version(__u16 version) {
    return version >= SSL_VERSION30 && version <= TLS_VERSION13;
}

// set_tls_offered_version sets the bit corresponding to the offered version in the offered_versions field of tls_info
static __always_inline void set_tls_offered_version(tls_info_t *tls_info, __u16 version) {
    switch (version) {
        case SSL_VERSION30:
            tls_info->offered_versions |= SSL_VERSION30_BIT;
            break;
        case TLS_VERSION10:
            tls_info->offered_versions |= TLS_VERSION10_BIT;
            break;
        case TLS_VERSION11:
            tls_info->offered_versions |= TLS_VERSION11_BIT;
            break;
        case TLS_VERSION12:
            tls_info->offered_versions |= TLS_VERSION12_BIT;
            break;
        case TLS_VERSION13:
            tls_info->offered_versions |= TLS_VERSION13_BIT;
            break;
        default:
            break;
    }
}

// tls_pq_group_bit returns the offered_pq_groups bit of a post-quantum or hybrid group, or 0 for any other group.
// It runs for every group a ClientHello lists, so it uses range checks rather than a switch.
static __always_inline __u8 tls_pq_group_bit(__u16 group) {
    __u16 index = group - TLS_GROUP_SECP256R1_MLKEM768;
    if (index <= TLS_GROUP_SECP384R1_MLKEM1024 - TLS_GROUP_SECP256R1_MLKEM768) {
        return TLS_PQ_GROUP_SECP256R1_MLKEM768_BIT << index;
    }
    index = group - TLS_GROUP_MLKEM512;
    if (index <= TLS_GROUP_MLKEM1024 - TLS_GROUP_MLKEM512) {
        return TLS_PQ_GROUP_MLKEM512_BIT << index;
    }
    return group == TLS_GROUP_X25519_KYBER768_DRAFT00 ? TLS_PQ_GROUP_X25519_KYBER768_DRAFT00_BIT : 0;
}

// TLS Record Header (RFC 5246 Section 6.2.1)
//
//  +---------+---------+---------+-----------+
//  | type(1) |     version(2)    | length(2) |
//  +---------+---------+---------+-----------+
//  type:    1 byte (TLS_CONTENT_TYPE)
//  version: 2 bytes (e.g., 0x03 0x03 for TLS 1.2)
//  length:  2 bytes (total number of payload bytes following this header)

// read_tls_record_header reads the TLS record header from the packet
// Reference: RFC 5246 Section 6.2.1 (Record Layer), https://tools.ietf.org/html/rfc5246#section-6.2.1
// Validates the record version and length. It does not require the record to fit in the packet: is_tls applies the
// bound that suits each content type.
static __always_inline bool read_tls_record_header(struct __sk_buff *skb, __u32 header_offset, __u32 data_end, tls_record_header_t *tls_hdr) {
    // Ensure there's enough space for TLS record header
    if (header_offset + sizeof(tls_record_header_t) > data_end) {
        return false;
    }

    // Read TLS record header
    if (bpf_skb_load_bytes(skb, header_offset, tls_hdr, sizeof(tls_record_header_t)) < 0) {
        return false;
    }

    // Convert fields to host byte order
    tls_hdr->version = bpf_ntohs(tls_hdr->version);
    tls_hdr->length = bpf_ntohs(tls_hdr->length);

    // Validate version and length. An invalid version clears content_type, so callers can't mistake the bytes for a
    // record header.
    if (!is_valid_tls_version(tls_hdr->version)) {
        tls_hdr->content_type = 0;
        return false;
    }
    // Application data is encrypted, so it can exceed the plaintext limit. Past the ciphertext limit, content_type is
    // cleared too: the entry program trusts the header of an application data record that doesn't fit.
    if (tls_hdr->content_type == TLS_APPLICATION_DATA) {
        if (tls_hdr->length <= TLS_MAX_CIPHERTEXT_LENGTH) {
            return true;
        }
        tls_hdr->content_type = 0;
        return false;
    }
    return tls_hdr->length <= TLS_MAX_PAYLOAD_LENGTH;
}

// tls_version_from_record returns the negotiated version that a record header shows, or 0 if it shows none.
// After the handshake, TLS 1.0 and 1.1 write the negotiated version in each record header. TLS 1.2 and 1.3 both write
// 0x0303 (RFC 8446 Section 5.1), so that value can't tell them apart. Only application data is trusted: handshake and
// alert records can be sent before a version is agreed.
static __always_inline __u16 tls_version_from_record(const tls_record_header_t *hdr) {
    if (hdr->content_type != TLS_APPLICATION_DATA) {
        return 0;
    }
    if (hdr->version == TLS_VERSION10 || hdr->version == TLS_VERSION11) {
        return hdr->version;
    }
    return 0;
}

// TLS Handshake Message Header (RFC 5246 Section 7.4), followed by the version that starts every Client/Server Hello
//  +-------------------+-------------------+------------+
//  | handshake_type(1) |   length(3 bytes) | version(2) |
//  +-------------------+-------------------+------------+
//
// The handshake_type identifies the handshake message (e.g., ClientHello, ServerHello).
// length indicates the size of the handshake message that follows (not including the type and length).
typedef struct {
    __u8 handshake_type;
    __u8 length[TLS_HANDSHAKE_LENGTH];
    __u16 version;
} __attribute__((packed)) tls_hello_prefix_t;

static __always_inline __u32 tls_handshake_length(const tls_hello_prefix_t *prefix) {
    return (prefix->length[0] << 16) | (prefix->length[1] << 8) | prefix->length[2];
}

// is_valid_tls_hello checks that a handshake record starts with a ClientHello or a ServerHello, and sets hello_type to
// its handshake type.
// A record can carry several handshake messages (TLS 1.2 servers often send ServerHello, Certificate,
// ServerKeyExchange and ServerHelloDone in one record), and the record, or a large ClientHello, can span several
// packets. So the record is not required to fit in the packet. Instead, every byte read here must be in the packet,
// and the hello must be consistent with the record: a hello handshake type, a message that is long enough to be a
// hello and fits in the record, a valid hello version, and a session_id of at most 32 bytes that fits in the hello.
static __always_inline bool is_valid_tls_hello(struct __sk_buff *skb, __u32 header_offset, __u32 data_end, const tls_record_header_t *hdr, __u8 *hello_type) {
    __u32 handshake_offset = header_offset + sizeof(tls_record_header_t);
    // The hello must hold its fixed fields up to the session_id length in this packet. A real first packet always does.
    __u32 session_id_length_offset = handshake_offset + sizeof(tls_hello_prefix_t) + RANDOM_LENGTH;
    if (session_id_length_offset + SESSION_ID_LENGTH > data_end) {
        return false;
    }
    tls_hello_prefix_t prefix;
    if (bpf_skb_load_bytes(skb, handshake_offset, &prefix, sizeof(prefix)) < 0) {
        return false;
    }

    if (prefix.handshake_type != TLS_HANDSHAKE_CLIENT_HELLO && prefix.handshake_type != TLS_HANDSHAKE_SERVER_HELLO) {
        return false;
    }
    *hello_type = prefix.handshake_type;

    __u32 handshake_length = tls_handshake_length(&prefix);
    // The session_id check below also rejects hellos shorter than TLS_MIN_HELLO_LENGTH; checking here first skips a load.
    if (handshake_length < TLS_MIN_HELLO_LENGTH || handshake_length + TLS_HELLO_MESSAGE_HEADER_SIZE > hdr->length) {
        return false;
    }

    if (!is_valid_tls_version(bpf_ntohs(prefix.version))) {
        return false;
    }

    __u8 session_id_length;
    if (bpf_skb_load_bytes(skb, session_id_length_offset, &session_id_length, SESSION_ID_LENGTH) < 0) {
        return false;
    }
    return session_id_length <= MAX_SESSION_ID_LENGTH && handshake_length >= TLS_MIN_HELLO_LENGTH + session_id_length;
}

// is_tls checks if the packet is a TLS packet by reading and validating the TLS record header
// Reference: RFC 5246 Section 6.2.1 (Record Layer), https://tools.ietf.org/html/rfc5246#section-6.2.1
// Validates that content_type matches known TLS types (Handshake, Application Data, etc.).
// Handshake records must start with a hello (see is_valid_tls_hello), whose handshake type is set in hello_type. Other
// records must fit in the packet.
static __always_inline bool is_tls(struct __sk_buff *skb, __u32 header_offset, __u32 data_end, tls_record_header_t *tls_hdr, __u8 *hello_type) {
    // Read and validate the TLS record header
    if (!read_tls_record_header(skb, header_offset, data_end, tls_hdr)) {
        return false;
    }

    switch (tls_hdr->content_type) {
    case TLS_HANDSHAKE:
        return is_valid_tls_hello(skb, header_offset, data_end, tls_hdr, hello_type);
    case TLS_APPLICATION_DATA:
    case TLS_CHANGE_CIPHER_SPEC:
    case TLS_ALERT:
        return header_offset + sizeof(tls_record_header_t) + tls_hdr->length <= data_end;
    default:
        return false;
    }
}

// parse_tls_alert records the description of the first plaintext fatal alert of a handshake, which is how a peer
// rejects it: a server refusing a ClientHello (handshake_failure, protocol_version, insufficient_security), a TLS 1.2
// server refusing a client certificate (handshake_failure, bad_certificate, unknown_ca), or a TLS 1.3 server
// refusing the ClientHello that answers a HelloRetryRequest.
// Reference: RFC 8446 Section 6, https://tools.ietf.org/html/rfc8446#section-6
// A plaintext alert record holds exactly 2 bytes: TLS 1.2 encrypts alerts after ChangeCipherSpec, making them
// longer, and TLS 1.3 sends them as application data. This length check is the guard that matters: the socket filter
// reads only a segment's first record, and a TLS 1.2 ChangeCipherSpec rarely starts one (the client's follows
// ClientKeyExchange; the server's follows NewSessionTicket when it issues a ticket, or the ServerHello on resumption,
// and starts the server's final flight only otherwise). encrypted_sides is then set by the sender's first application
// data record that starts a segment, and stays clear for a side that never starts one with a record header. It is a
// best-effort second guard against ciphertext that happens to start a segment like an alert. offset points at the
// alert, after the record header, and sender is the TLS_SIDE_* bit of the side that sent it.
static __always_inline void parse_tls_alert(struct __sk_buff *skb, __u32 offset, __u32 data_end, tls_record_header_t *tls_hdr, tls_info_wrapper_t *wrapper, __u8 sender) {
    if (tls_hdr->length != TLS_ALERT_LENGTH || offset + TLS_ALERT_LENGTH > data_end) {
        return;
    }
    if (wrapper->info.alert_description != 0) {
        return;
    }
    if (wrapper->encrypted_sides & sender) {
        return;
    }
    __u8 alert[TLS_ALERT_LENGTH];
    if (bpf_skb_load_bytes(skb, offset, alert, TLS_ALERT_LENGTH) < 0) {
        return;
    }
    // close_notify (0) isn't a rejection, and 0 means "no alert" in tls_info_t
    if (alert[0] != TLS_ALERT_LEVEL_FATAL || alert[1] == 0) {
        return;
    }
    wrapper->info.alert_description = alert[1];
    if (wrapper->flags & TLS_SERVER_HELLO_SEEN_ANY) {
        increment_telemetry_count(tls_alert_after_server_hello);
    } else {
        increment_telemetry_count(tls_alert_before_server_hello);
    }
}

// Outcome of parsing a Client or Server Hello
typedef enum {
    // Parsed to the end of the hello, or to supported_versions when that is all that is left to read
    TLS_HELLO_PARSED,
    // The hello continues in a later packet before the parser found what it needs
    TLS_HELLO_TRUNCATED,
    // Walked MAX_EXTENSIONS extensions without finding the extensions sought or reaching the end of the extensions
    TLS_HELLO_EXTENSION_LIMIT,
    // A length field points past the end of the structure that contains it, or a
    // ServerHello's legacy_version or selected supported_versions is one no real
    // ServerHello carries
    TLS_HELLO_MALFORMED,
} tls_hello_status_t;

typedef enum {
    TLS_READ_OK,
    // The field continues past the end of the packet
    TLS_READ_TRUNCATED,
    // The field continues past the end of the structure that contains it
    TLS_READ_MALFORMED,
} tls_read_status_t;

// tls_read reads size bytes at offset, checking them against end, the end of the structure that contains them, and
// against data_end, the end of the packet.
static __always_inline tls_read_status_t tls_read(struct __sk_buff *skb, __u32 offset, void *to, __u32 size, __u32 end, __u32 data_end) {
    if (offset + size > end) {
        return TLS_READ_MALFORMED;
    }
    if (offset + size > data_end || bpf_skb_load_bytes(skb, offset, to, size) < 0) {
        return TLS_READ_TRUNCATED;
    }
    return TLS_READ_OK;
}

// tls_read_stop is the hello status after a read that did not succeed.
static __always_inline tls_hello_status_t tls_read_stop(tls_read_status_t status) {
    return status == TLS_READ_MALFORMED ? TLS_HELLO_MALFORMED : TLS_HELLO_TRUNCATED;
}

// Where the parse of a ClientHello supported_versions list stopped, so that it can go on in the next segment
typedef struct {
    // The end of the list, or of the extension while the list length is unread
    __u32 end;
    __u8 need_length;
    __u8 versions_read;
    __u8 has_carry;
    // The first byte of a version that the end of the packet splits
    __u8 carry;
} tls_versions_progress_t;

// tls_max_versions is the number of versions the supported_versions extension of a hello holds at most: a ClientHello
// list is read up to MAX_SUPPORTED_VERSIONS entries, and a ServerHello holds one selected_version.
static __always_inline int tls_max_versions(bool is_client_hello) {
    return is_client_hello ? MAX_SUPPORTED_VERSIONS : 1;
}

// parse_offered_versions reads the supported_versions list of a ClientHello from offset into found, starting from
// progress, and leaves in progress where it stopped if the list continues past the end of the packet. It also leaves
// the last version read in found->chosen_version: a ServerHello selected_version is read as a list of one version
// without a length. max_versions, MAX_SUPPORTED_VERSIONS or 1, is the number of versions read, and a constant 1 lets
// the compiler drop the other iterations of the unrolled loop.
static __always_inline tls_hello_status_t parse_offered_versions(struct __sk_buff *skb, __u32 offset, __u32 data_end, tls_info_t *found, tls_versions_progress_t *progress, int max_versions) {
    tls_read_status_t status;

    if (progress->need_length) {
        __u8 list_length;
        status = tls_read(skb, offset, &list_length, SINGLE_BYTE_LENGTH, progress->end, data_end);
        if (status != TLS_READ_OK) {
            return tls_read_stop(status);
        }
        offset += SINGLE_BYTE_LENGTH;
        __u32 list_end = offset + list_length;
        // The list holds at least one version (RFC 8446 Section 4.2.1), and fills the extension: a continued parse
        // resumes the walk at the end of the list.
        if (list_length < PROTOCOL_VERSION_LENGTH || list_end != progress->end) {
            return TLS_HELLO_MALFORMED;
        }
        progress->end = list_end;
        progress->need_length = 0;
    }

    if (progress->has_carry) {
        __u8 low;
        status = tls_read(skb, offset, &low, SINGLE_BYTE_LENGTH, progress->end, data_end);
        if (status != TLS_READ_OK) {
            return tls_read_stop(status);
        }
        found->chosen_version = (__u16)progress->carry << 8 | low;
        set_tls_offered_version(found, found->chosen_version);
        progress->has_carry = 0;
        progress->versions_read++;
        offset += SINGLE_BYTE_LENGTH;
    }

    #pragma unroll(MAX_SUPPORTED_VERSIONS)
    for (int i = 0; i < MAX_SUPPORTED_VERSIONS; i++) {
        if (i >= max_versions || progress->versions_read >= max_versions || offset + PROTOCOL_VERSION_LENGTH > progress->end) {
            break;
        }
        __u16 version;
        status = tls_read(skb, offset, &version, PROTOCOL_VERSION_LENGTH, progress->end, data_end);
        if (status != TLS_READ_OK) {
            // A version split by the end of the packet: keep its first byte
            if (status == TLS_READ_TRUNCATED && offset < data_end &&
                tls_read(skb, offset, &progress->carry, SINGLE_BYTE_LENGTH, progress->end, data_end) == TLS_READ_OK) {
                progress->has_carry = 1;
            }
            return tls_read_stop(status);
        }
        found->chosen_version = bpf_ntohs(version);
        set_tls_offered_version(found, found->chosen_version);
        progress->versions_read++;
        offset += PROTOCOL_VERSION_LENGTH;
    }

    if (offset + PROTOCOL_VERSION_LENGTH <= progress->end) {
        // More than MAX_SUPPORTED_VERSIONS entries: found holds only the first ones
        return TLS_HELLO_EXTENSION_LIMIT;
    }
    return offset == progress->end ? TLS_HELLO_PARSED : TLS_HELLO_MALFORMED;
}

// parse_supported_versions_extension parses the supported_versions extension of a ClientHello or ServerHello into
// found. The caller publishes found if the extension was read, or if a ClientHello list was cut at
// MAX_SUPPORTED_VERSIONS entries (TLS_HELLO_EXTENSION_LIMIT): the versions read were offered, even if others were too.
// References:
// - For TLS 1.3 supported_versions extension: RFC 8446 Section 4.2.1: https://tools.ietf.org/html/rfc8446#section-4.2.1
// For ClientHello this extension contains a list of supported versions (2 bytes each) preceded by a 1-byte length.
//  supported_versions extension structure:
//   +-----+--------------------+
//   | len(1) | versions(2 * N) |
//   +-----+--------------------+
// For ServerHello (TLS 1.3), it contains a single selected_version (2 bytes).
//   +---------------------+
//   | selected_version(2) |
//   +---------------------+
// offset and extension_end delimit the extension data. progress tells where the parse stopped if the extension
// continues past the end of the packet.
static __always_inline tls_hello_status_t parse_supported_versions_extension(struct __sk_buff *skb, __u32 offset, __u32 extension_end, __u32 data_end, tls_info_t *found, bool is_client_hello, tls_versions_progress_t *progress) {
    if (is_client_hello) {
        progress->end = extension_end;
        progress->need_length = 1;
    } else {
        // The selected_version is read as a list of one version without a length, so that a version split by the end
        // of the packet resumes like a ClientHello list.
        progress->end = offset + PROTOCOL_VERSION_LENGTH;
        if (progress->end > extension_end) {
            return TLS_HELLO_MALFORMED;
        }
    }
    return parse_offered_versions(skb, offset, data_end, found, progress, tls_max_versions(is_client_hello));
}

// tls_hello_resume_versions records in resume where a ClientHello supported_versions list, or a ServerHello
// selected_version, that continues in the next segment resumes.
static __always_inline void tls_hello_resume_versions(const tls_versions_progress_t *progress, __u32 data_end, const tls_info_t *found, tls_hello_resume_t *resume) {
    resume->mode = TLS_HELLO_RESUME_SUPPORTED_VERSIONS;
    resume->versions_end = progress->end - data_end;
    resume->versions_need_length = progress->need_length;
    resume->versions_read = progress->versions_read;
    resume->versions_has_carry = progress->has_carry;
    resume->versions_carry = progress->carry;
    resume->offered_versions = found->offered_versions;
}

// tls_hello_resume_extensions records in resume where a hello extension walk that stopped at next_extension, at or past
// the end of the packet, resumes. The extension data before next_extension doesn't need to be read, so the
// next segment is enough to go on. A header that the end of the packet splits is carried over.
static __always_inline void tls_hello_resume_extensions(struct __sk_buff *skb, __u32 next_extension, __u32 extensions_end, __u32 data_end, tls_hello_resume_t *resume) {
    resume->remaining = extensions_end - data_end;
    if (next_extension >= data_end) {
        resume->mode = TLS_HELLO_RESUME_EXTENSIONS;
        resume->skip = next_extension - data_end;
        return;
    }
    __u32 header_length = data_end - next_extension;
    if (header_length >= MIN_EXTENSION_HEADER_LENGTH ||
        bpf_skb_load_bytes(skb, next_extension, resume->header, 1) < 0 ||
        (header_length > 1 && bpf_skb_load_bytes(skb, next_extension + 1, &resume->header[1], 1) < 0) ||
        (header_length > 2 && bpf_skb_load_bytes(skb, next_extension + 2, &resume->header[2], 1) < 0)) {
        return;
    }
    resume->mode = TLS_HELLO_RESUME_EXTENSION_HEADER;
    resume->header_length = header_length;
}

// parse_key_share_extension reads the group of the key_share extension of a ServerHello into found.
// Reference: RFC 8446 Section 4.2.8: https://tools.ietf.org/html/rfc8446#section-4.2.8
// In a ServerHello the extension holds one KeyShareEntry, and in a HelloRetryRequest only the selected_group. Both
// start with the 2-byte group:
//   ServerHello:
//   +----------+-------------------------+-----------------------------------+
//   | group(2) | key_exchange_length(2)  | key_exchange(key_exchange_length) |
//   +----------+-------------------------+-----------------------------------+
//   HelloRetryRequest:
//   +-------------------+
//   | selected_group(2) |
//   +-------------------+
// offset and extension_end delimit the extension data.
static __always_inline tls_hello_status_t parse_key_share_extension(struct __sk_buff *skb, __u32 offset, __u32 extension_end, __u32 data_end, tls_info_t *found) {
    __u16 group;
    tls_read_status_t status = tls_read(skb, offset, &group, NAMED_GROUP_LENGTH, extension_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    found->key_exchange_group = bpf_ntohs(group);
    return TLS_HELLO_PARSED;
}

// parse_supported_groups_extension reads the post-quantum groups that the supported_groups extension of a ClientHello
// offers into found.
// Reference: RFC 8446 Section 4.2.7: https://tools.ietf.org/html/rfc8446#section-4.2.7
//   +-------------------------+-----------------------+
//   | named_group_list_len(2) | named_groups(2 * N)   |
//   +-------------------------+-----------------------+
// offset and extension_end delimit the extension data. found is set only if the whole list is read, or if the list is
// cut at MAX_SUPPORTED_GROUPS entries: the groups read were offered, even if others were too. A list that continues in
// a later packet, or a malformed one, sets nothing. A malformed list leaves the rest of the hello valid: the groups are
// only skipped.
static __always_inline void parse_supported_groups_extension(struct __sk_buff *skb, __u32 offset, __u32 extension_end, __u32 data_end, tls_info_t *found) {
    __u16 list_length;
    tls_read_status_t status = tls_read(skb, offset, &list_length, EXTENSION_LENGTH_FIELD, extension_end, data_end);
    if (status != TLS_READ_OK) {
        return;
    }
    offset += EXTENSION_LENGTH_FIELD;
    __u32 list_end = offset + bpf_ntohs(list_length);
    // The list fills the extension
    if (list_end != extension_end) {
        return;
    }

    // The list holds 2-byte groups
    if (list_length & bpf_htons(1)) {
        return;
    }
    // The first MAX_SUPPORTED_GROUPS groups are read, and they must all be in the packet. Checking this once keeps
    // the unrolled loop small.
    __u32 read_end = list_end;
    if (read_end > offset + MAX_SUPPORTED_GROUPS * NAMED_GROUP_LENGTH) {
        read_end = offset + MAX_SUPPORTED_GROUPS * NAMED_GROUP_LENGTH;
    }
    if (read_end > data_end) {
        return;
    }

    __u8 groups = 0;
    #pragma unroll(MAX_SUPPORTED_GROUPS)
    for (int i = 0; i < MAX_SUPPORTED_GROUPS; i++) {
        if (offset >= read_end) {
            break;
        }
        __u16 group;
        if (bpf_skb_load_bytes(skb, offset, &group, NAMED_GROUP_LENGTH) < 0) {
            return;
        }
        groups |= tls_pq_group_bit(bpf_ntohs(group));
        offset += NAMED_GROUP_LENGTH;
    }

    // More than MAX_SUPPORTED_GROUPS groups: groups holds only those of the first ones
    found->offered_pq_groups = groups;
}

// Where an extension's data is in the packet. A zero end means the extension wasn't found.
typedef struct {
    __u32 start;
    __u32 end;
} tls_extension_t;

// parse_tls_extensions walks the extensions of a ClientHello or ServerHello and parses supported_versions into found,
// and for a ServerHello also key_share. For a ClientHello it leaves where supported_groups is in groups, if it found
// it: its list is read by another program, as reading it here takes the verifier past its limit on some kernels.
// References:
// - RFC 5246 Section 7.4.1.4 (Hello Extensions): https://tools.ietf.org/html/rfc5246#section-7.4.1.4
// - For TLS 1.3 supported_versions extension: RFC 8446 Section 4.2.1: https://tools.ietf.org/html/rfc8446#section-4.2.1
// - For TLS 1.3 key_share extension: RFC 8446 Section 4.2.8: https://tools.ietf.org/html/rfc8446#section-4.2.8
// ASCII snippet for a single extension:
//   +---------+---------+--------------------------------+
//   | ext_type(2) | ext_length(2) | ext_data(ext_length) |
//   +---------+---------+--------------------------------+
// For multiple extensions, they are just concatenated one after another.
// The walk only reads extension headers, and always moves to the end of the current extension, so it stays aligned
// whatever an extension contains. It goes on to the end of the extensions, since supported_groups and key_share can
// come before or after supported_versions: it only records where they are, as stopping once all are found would let
// the compiler copy the unrolled loop for each combination found.
// The extensions found are parsed once, after the walk, to keep the unrolled loop small, and even if the walk stopped
// at an extension that continues in a later packet.
// TLS_HELLO_PARSED means supported_versions was parsed, or the walk reached the end of the extensions without it.
// supported_versions_found tells which. Unless the status is TLS_HELLO_MALFORMED, a key_share that was read is in found
// whatever the status. For a hello that continues past the end of the packet before supported_versions has been read,
// resume tells where the parse goes on in the next segment, including in a key_share group that the end of the packet
// splits. A ClientHello whose supported_versions was parsed also resumes, for supported_groups only, if groups_pending
// says no earlier segment had supported_groups and this one doesn't either. With defer_groups_walk, that resume is left
// for the caller to hand to the continuation program: skip and remaining are then offsets in this packet, and the walk
// restarts at the first extension.
static __always_inline tls_hello_status_t parse_tls_extensions(struct __sk_buff *skb, __u32 offset, __u32 extensions_end, __u32 data_end, tls_info_t *found, bool *supported_versions_found, bool is_client_hello, bool groups_pending, bool defer_groups_walk, tls_extension_t *groups, tls_hello_resume_t *resume) {
    __u32 extensions_start = offset;
    // An extension ends after its header, so a zero end means the extension wasn't found.
    __u32 sv_start = 0;
    __u32 sv_end = 0;
    __u32 ks_start = 0;
    __u32 ks_end = 0;
    tls_hello_status_t walk_status = TLS_HELLO_EXTENSION_LIMIT;

    #pragma unroll(MAX_EXTENSIONS)
    for (int i = 0; i < MAX_EXTENSIONS; i++) {
        if (offset >= extensions_end) {
            walk_status = TLS_HELLO_PARSED;
            break;
        }

        __u16 extension_header[2]; // type, length
        tls_read_status_t status = tls_read(skb, offset, extension_header, MIN_EXTENSION_HEADER_LENGTH, extensions_end, data_end);
        if (status != TLS_READ_OK) {
            walk_status = tls_read_stop(status);
            break;
        }
        __u32 extension_start = offset + MIN_EXTENSION_HEADER_LENGTH;
        __u32 extension_end = extension_start + bpf_ntohs(extension_header[1]);
        if (extension_end > extensions_end) {
            walk_status = TLS_HELLO_MALFORMED;
            break;
        }
        offset = extension_end;

        __u16 extension_type = bpf_ntohs(extension_header[0]);
        if (extension_type == SUPPORTED_VERSIONS_EXTENSION) {
            sv_start = extension_start;
            sv_end = extension_end;
        } else if (is_client_hello && extension_type == SUPPORTED_GROUPS_EXTENSION) {
            groups->start = extension_start;
            groups->end = extension_end;
        } else if (!is_client_hello && extension_type == KEY_SHARE_EXTENSION) {
            // A ClientHello key_share lists the client's shares, not the negotiated group.
            ks_start = extension_start;
            ks_end = extension_end;
        }
    }
    if (walk_status == TLS_HELLO_EXTENSION_LIMIT && offset >= extensions_end) {
        // The last extension walked was the last one
        walk_status = TLS_HELLO_PARSED;
    }

    // The walk can find a malformed extension after supported_versions, and a malformed hello publishes nothing.
    if (walk_status == TLS_HELLO_MALFORMED) {
        return TLS_HELLO_MALFORMED;
    }
    if (ks_end != 0 && parse_key_share_extension(skb, ks_start, ks_end, data_end, found) == TLS_HELLO_MALFORMED) {
        return TLS_HELLO_MALFORMED;
    }
    *supported_versions_found = sv_end != 0;
    if (is_client_hello) {
        resume->groups_seen = !groups_pending || groups->end != 0;
    }
    tls_hello_status_t status = walk_status;
    if (sv_end != 0) {
        tls_versions_progress_t progress = {0};
        status = parse_supported_versions_extension(skb, sv_start, sv_end, data_end, found, is_client_hello, &progress);
        if (status == TLS_HELLO_TRUNCATED) {
            tls_hello_resume_versions(&progress, data_end, found, resume);
            resume->remaining = extensions_end - data_end;
            return status;
        }
        // Clients shuffle their extensions, so supported_groups can still be in the next segment.
        if (!is_client_hello || status != TLS_HELLO_PARSED || resume->groups_seen) {
            return status;
        }
        resume->groups_only = 1;
        if (defer_groups_walk) {
            // Setting up the resume here, or keeping the walk's status or offset until here, makes the verifier walk
            // the parse above once per path of the walk, past its limit on 4.x kernels. So the walk restarts at the
            // first extension, if the extensions continue past this packet.
            if (extensions_end > data_end) {
                resume->mode = TLS_HELLO_RESUME_EXTENSIONS;
                resume->skip = extensions_start;
                resume->remaining = extensions_end;
            }
            return status;
        }
    }
    if (walk_status == TLS_HELLO_TRUNCATED) {
        tls_hello_resume_extensions(skb, offset, extensions_end, data_end, resume);
        if (!is_client_hello && ks_end == offset && ks_start + NAMED_GROUP_LENGTH > data_end) {
            // The boundary splits the group of the key_share, the last extension walked: its header was read, so at
            // most one byte of the group is in this packet. The group is read in the next segment, then the walk goes
            // on after key_share as recorded above.
            resume->mode = TLS_HELLO_RESUME_KEY_SHARE_GROUP;
            resume->header_length = data_end - ks_start;
            if (resume->header_length > 0 && bpf_skb_load_bytes(skb, ks_start, resume->header, 1) < 0) {
                resume->mode = TLS_HELLO_RESUME_EXTENSIONS;
            }
        }
    }
    return status;
}

// skip_random_and_session_id skips the Random (32 bytes) and the Session ID of a Client or Server Hello
// References:
// - RFC 5246 Section 7.4.1.2 (Client Hello and Server Hello): https://tools.ietf.org/html/rfc5246#section-7.4.1.2
// offset points at the random field, and is moved past the session_id on success.
static __always_inline tls_read_status_t skip_random_and_session_id(struct __sk_buff *skb, __u32 *offset, __u32 hello_end, __u32 data_end) {
    *offset += RANDOM_LENGTH;

    __u8 session_id_length;
    tls_read_status_t status = tls_read(skb, *offset, &session_id_length, SESSION_ID_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return status;
    }
    if (session_id_length > MAX_SESSION_ID_LENGTH) {
        return TLS_READ_MALFORMED;
    }
    *offset += SESSION_ID_LENGTH + session_id_length;
    return TLS_READ_OK;
}

// parse_client_hello parses the ClientHello message and populates tags
// Reference: RFC 5246 Section 7.4.1.2 (Client Hello), https://tools.ietf.org/html/rfc5246
// After the handshake header (handshake_type + length), the ClientHello fields are:
// +----------------------------+
// | client_version (2)         |
// +----------------------------+
// | random (32)                |
// +----------------------------+
// | session_id_length (1)      |
// | session_id (...)           |
// +----------------------------+
// | cipher_suites_length(2)    |
// | cipher_suites(...)         |
// +----------------------------+
// | compression_methods_len(1) |
// | compression_methods(...)   |
// +----------------------------+
// | extensions_length (2)      |
// | extensions(...)            |
// +----------------------------+
// offset points at client_version, and hello_end is the end of the ClientHello.
// When supported_versions is present it lists the offered versions and client_version must be ignored (RFC 8446
// Section 4.2.1), so the offered versions are published only once supported_versions has been read or is known to be
// absent. resume is filled if the extensions continue in the next segment and the parse can resume there. groups is
// where supported_groups is, if it was found and the hello isn't malformed.
static __always_inline tls_hello_status_t parse_client_hello(struct __sk_buff *skb, __u32 offset, __u32 hello_end, __u32 data_end, tls_info_t *tags, tls_extension_t *groups, tls_hello_resume_t *resume) {
    tls_read_status_t status;

    __u16 client_version;
    status = tls_read(skb, offset, &client_version, PROTOCOL_VERSION_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    client_version = bpf_ntohs(client_version);

    // TLS 1.2 is the highest version we will see in the header. If the connection is actually a higher version (1.3),
    // it must be extracted from the extensions. Lower versions (1.0, 1.1) will not have extensions.
    if (client_version != TLS_VERSION12) {
        set_tls_offered_version(tags, client_version);
        return TLS_HELLO_PARSED;
    }
    offset += PROTOCOL_VERSION_LENGTH;

    status = skip_random_and_session_id(skb, &offset, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }

    __u16 cipher_suites_length;
    status = tls_read(skb, offset, &cipher_suites_length, CIPHER_SUITES_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    offset += CIPHER_SUITES_LENGTH + bpf_ntohs(cipher_suites_length);

    __u8 compression_methods_length;
    status = tls_read(skb, offset, &compression_methods_length, COMPRESSION_METHODS_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    offset += COMPRESSION_METHODS_LENGTH + compression_methods_length;

    tls_info_t found = {0};
    bool supported_versions_found = false;
    tls_hello_status_t hello_status = TLS_HELLO_PARSED;

    // The extensions are optional
    if (offset != hello_end) {
        __u16 extensions_length;
        status = tls_read(skb, offset, &extensions_length, EXTENSION_LENGTH_FIELD, hello_end, data_end);
        if (status != TLS_READ_OK) {
            return tls_read_stop(status);
        }
        offset += EXTENSION_LENGTH_FIELD;
        __u32 extensions_end = offset + bpf_ntohs(extensions_length);
        if (extensions_end > hello_end) {
            return TLS_HELLO_MALFORMED;
        }

        hello_status = parse_tls_extensions(skb, offset, extensions_end, data_end, &found, &supported_versions_found, true, true, true, groups, resume);
        // Like the key exchange group of a ServerHello, the groups are published once read, unless the hello is
        // malformed, so that a ClientHello whose next segment never arrives still reports them. The accepted
        // limitation is that a continued ClientHello found malformed in a later segment keeps them: clearing them then
        // would be too late, as the next packet copies them to the connection stats (take_tls_tags), whose merge only
        // fills fields that are not set.
        if (hello_status == TLS_HELLO_MALFORMED) {
            groups->end = 0;
        }
        // A supported_versions list longer than MAX_SUPPORTED_VERSIONS still publishes the versions read. Without
        // supported_versions, the extension limit means it may lie past the walk, so nothing is published.
        bool partial_versions = hello_status == TLS_HELLO_EXTENSION_LIMIT && supported_versions_found;
        if (hello_status != TLS_HELLO_PARSED && !partial_versions) {
            return hello_status;
        }
    }

    if (!supported_versions_found) {
        set_tls_offered_version(&found, client_version);
    }
    tags->offered_versions |= found.offered_versions;
    return hello_status;
}

// parse_server_hello_version reads the version a ServerHello chose, and its key exchange group, into hello. offset
// points at the extensions_length field, or at hello_end when the hello has no extensions. resume is filled if the
// extensions continue in the next segment before supported_versions has been read, and the parse can resume there.
static __always_inline tls_hello_status_t parse_server_hello_version(struct __sk_buff *skb, __u32 offset, __u32 hello_end, __u32 data_end, __u16 server_version, tls_info_t *hello, tls_hello_resume_t *resume) {
    tls_read_status_t status;

    // TLS 1.3 sets legacy_version to TLS 1.2 (RFC 8446 Section 4.1.3), so a ServerHello with TLS 1.3 there is not
    // a real one. Lower versions (1.0, 1.1) will not have extensions.
    if (server_version == TLS_VERSION13) {
        return TLS_HELLO_MALFORMED;
    }
    if (server_version != TLS_VERSION12) {
        hello->chosen_version = server_version;
        return TLS_HELLO_PARSED;
    }

    tls_info_t found = {0};
    bool supported_versions_found = false;

    // The extensions are optional
    if (offset != hello_end) {
        __u16 extensions_length;
        status = tls_read(skb, offset, &extensions_length, EXTENSION_LENGTH_FIELD, hello_end, data_end);
        if (status != TLS_READ_OK) {
            // The packet ends at or inside extensions_length: the walk resumes after it, up to the end of the hello.
            if (status == TLS_READ_TRUNCATED && offset + EXTENSION_LENGTH_FIELD > data_end) {
                tls_hello_resume_extensions(skb, offset + EXTENSION_LENGTH_FIELD, hello_end, data_end, resume);
            }
            return tls_read_stop(status);
        }
        offset += EXTENSION_LENGTH_FIELD;
        __u32 extensions_end = offset + bpf_ntohs(extensions_length);
        if (extensions_end > hello_end) {
            return TLS_HELLO_MALFORMED;
        }

        tls_extension_t groups = {0};
        tls_hello_status_t hello_status = parse_tls_extensions(skb, offset, extensions_end, data_end, &found, &supported_versions_found, false, false, false, &groups, resume);
        // A ServerHello can only select TLS 1.3 in supported_versions (RFC 8446 Section 4.2.1), so one that selects
        // anything else is not a real one.
        if (hello_status == TLS_HELLO_PARSED && supported_versions_found && found.chosen_version != TLS_VERSION13) {
            return TLS_HELLO_MALFORMED;
        }
        // The group goes into hello once read, even if the version is only read in the next segment;
        // parse_server_hello decides what is published.
        hello->key_exchange_group = found.key_exchange_group;
        if (hello_status != TLS_HELLO_PARSED) {
            return hello_status;
        }
    }

    hello->chosen_version = supported_versions_found ? found.chosen_version : server_version;
    return TLS_HELLO_PARSED;
}

// parse_server_hello parses the ServerHello message and populates tags
// Reference: RFC 5246 Section 7.4.1.2 (Server Hello), https://tools.ietf.org/html/rfc5246
// After the handshake header (handshake_type + length), the ServerHello fields are:
// +------------------------+
// | server_version (2)     |
// +------------------------+
// | random (32)            |
// +------------------------+
// | session_id_length (1)  |
// | session_id (...)       |
// +------------------------+
// | cipher_suite (2)       |
// +------------------------+
// | compression_method (1) |
// +------------------------+
// | extensions_length(2)   |
// | extensions(...)        |
// +------------------------+
// offset points at server_version, and hello_end is the end of the ServerHello.
// In TLS 1.3 the server_version field is set to TLS 1.2 and the negotiated version is in supported_versions, so a
// TLS 1.2 server_version is published only once supported_versions is known to be absent. The negotiated key
// exchange group is in key_share. resume is filled if the extensions continue in the next segment before
// supported_versions has been read, and the parse can resume there. retry_request is set for a HelloRetryRequest.
static __always_inline tls_hello_status_t parse_server_hello(struct __sk_buff *skb, __u32 offset, __u32 hello_end, __u32 data_end, tls_info_wrapper_t *wrapper, tls_hello_resume_t *resume, bool *retry_request) {
    tls_info_t *tags = &wrapper->info;
    tls_read_status_t status;

    __u16 server_version;
    status = tls_read(skb, offset, &server_version, PROTOCOL_VERSION_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    server_version = bpf_ntohs(server_version);
    offset += PROTOCOL_VERSION_LENGTH;

    // A HelloRetryRequest has a fixed random (RFC 8446 Section 4.1.3); its first 8 bytes tell it apart.
    __u32 random[2];
    status = tls_read(skb, offset, random, sizeof(random), hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    *retry_request = bpf_ntohl(random[0]) == 0xCF21AD74 && bpf_ntohl(random[1]) == 0xE59A6111;

    status = skip_random_and_session_id(skb, &offset, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }

    __u16 cipher_suite;
    status = tls_read(skb, offset, &cipher_suite, CIPHER_SUITES_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    offset += CIPHER_SUITES_LENGTH;

    __u8 compression_method;
    status = tls_read(skb, offset, &compression_method, COMPRESSION_METHODS_LENGTH, hello_end, data_end);
    if (status != TLS_READ_OK) {
        return tls_read_stop(status);
    }
    offset += COMPRESSION_METHODS_LENGTH;

    tls_info_t hello = {0};
    tls_hello_status_t hello_status = parse_server_hello_version(skb, offset, hello_end, data_end, server_version, &hello, resume);
    if (hello_status == TLS_HELLO_MALFORMED) {
        return hello_status;
    }
    cipher_suite = bpf_ntohs(cipher_suite);
    // A ServerHello after the one that ends the handshake's retries, with the same cipher suite, is of the same
    // handshake. One with another cipher suite is the first of its handshake, even one whose ClientHello the tuple did
    // not see (see below). The accepted limitation is that such a ServerHello with the previous handshake's cipher suite
    // counts as a later one: split, it publishes nothing from any segment, even the one that holds its version.
    const bool first_server_hello = !(wrapper->flags & TLS_SERVER_HELLO_SEEN_FINAL) || tags->cipher_suite != cipher_suite;
    if (resume->mode != TLS_HELLO_RESUME_NONE) {
        resume->cipher_suite = cipher_suite;
        resume->key_exchange_group = hello.key_exchange_group;
        resume->publish = first_server_hello;
    }
    // The cipher suite is published with the version, so data that merely starts like a hello publishes nothing. The
    // exception is the first ServerHello of a handshake that continues in the next segment: it publishes its cipher
    // suite, and its group if key_share is in this segment, right away, so that a handshake whose next segment never
    // arrives (a PMTU blackhole, a timeout) still reports them, as the continuation state is dropped at close without
    // publishing. A continued ServerHello found malformed in a later segment keeps them: clearing them then would be
    // too late, as the next packet copies them to the connection stats (take_tls_tags), whose merge only fills fields
    // that are not set. A later ServerHello of the same handshake publishes nothing from a segment that ends before its
    // version, so it can't replace the group of an accepted one.
    if (hello_status != TLS_HELLO_PARSED && !(first_server_hello && resume->mode != TLS_HELLO_RESUME_NONE)) {
        return hello_status;
    }
    // A ServerHello whose cipher suite differs from the one in tags is from another handshake, whose ClientHello did
    // not clear them: a tuple can see a server's packets but not its client's, for example where load balancing
    // rewrites the client's packets after the socket filter saw them. Its tags then replace the others together, as a
    // TLS 1.2 ServerHello has no key_share and must not keep a TLS 1.3 handshake's group, and no alert comes before a
    // ServerHello of the same handshake. A HelloRetryRequest and the ServerHello that follows it have the same cipher
    // suite (RFC 8446 Section 4.1.4), so the second only adds what it has, such as a version the first one gave when
    // the second never completes. A continued ServerHello does the same in its first segment, and the continuation
    // checks the cipher suite again when it publishes (see resume_tls_hello).
    const bool same_handshake = tags->cipher_suite == cipher_suite;
    tags->cipher_suite = cipher_suite;
    if (hello.chosen_version != 0 || !same_handshake) {
        tags->chosen_version = hello.chosen_version;
    }
    if (hello.key_exchange_group != 0 || !same_handshake) {
        tags->key_exchange_group = hello.key_exchange_group;
    }
    if (!same_handshake) {
        tags->alert_description = 0;
        tags->dhe_prime_size = 0;
    }
    return hello_status;
}

// count_tls_hello_status counts the outcome of parsing a hello.
static __always_inline void count_tls_hello_status(tls_hello_status_t status) {
    switch (status) {
    case TLS_HELLO_PARSED:
        increment_telemetry_count(tls_hello_parsed);
        break;
    case TLS_HELLO_TRUNCATED:
        increment_telemetry_count(tls_hello_truncated);
        break;
    case TLS_HELLO_EXTENSION_LIMIT:
        increment_telemetry_count(tls_hello_extension_limit);
        break;
    case TLS_HELLO_MALFORMED:
        increment_telemetry_count(tls_hello_malformed);
        break;
    }
}

// Where a hello and the record that holds it end, as packet offsets
typedef struct {
    __u32 hello_end;
    __u32 record_end;
} tls_hello_bounds_t;

// parse_tls_hello parses the ClientHello or ServerHello that starts the handshake record at record_offset, which
// is_tls has already accepted, populates the tags in wrapper, and counts the outcome.
// A ClientHello with a new random starts a new handshake, so it clears the tags of the previous one, which a new
// connection on a reused tuple would otherwise inherit. A retransmitted ClientHello, or the one that answers a
// HelloRetryRequest, has the same random (RFC 8446 Section 4.1.2) and keeps them. A ServerHello publishes its version,
// cipher suite and key exchange group (see parse_server_hello), and marks the handshake as past its ServerHello.
// resume is filled if the hello continues in the next segment and its parse can resume there; the outcome is then
// counted once that segment is parsed. groups is where the supported_groups of a ClientHello is, for the caller to read.
// bounds tells where the hello and its record end. Hellos that can't be read return TLS_HELLO_MALFORMED.
static __always_inline tls_hello_status_t parse_tls_hello(struct __sk_buff *skb, __u32 record_offset, __u32 data_end, tls_info_wrapper_t *wrapper, bool is_client_hello, tls_extension_t *groups, tls_hello_resume_t *resume, tls_hello_bounds_t *bounds) {
    tls_record_header_t record_header;
    if (bpf_skb_load_bytes(skb, record_offset, &record_header, sizeof(record_header)) < 0) {
        return TLS_HELLO_MALFORMED;
    }
    __u32 offset = record_offset + sizeof(record_header);
    tls_hello_prefix_t prefix;
    if (bpf_skb_load_bytes(skb, offset, &prefix, sizeof(prefix)) < 0) {
        return TLS_HELLO_MALFORMED;
    }

    // is_tls accepts only hellos, but the type must match the program parsing it.
    if (prefix.handshake_type != (is_client_hello ? TLS_HANDSHAKE_CLIENT_HELLO : TLS_HANDSHAKE_SERVER_HELLO)) {
        return TLS_HELLO_MALFORMED;
    }

    __u32 record_end = offset + bpf_ntohs(record_header.length);
    offset += TLS_HELLO_MESSAGE_HEADER_SIZE;
    __u32 hello_end = offset + tls_handshake_length(&prefix);
    bounds->hello_end = hello_end;
    bounds->record_end = record_end;

    if (hello_end < record_end) {
        increment_telemetry_count(tls_hello_multi_message);
    }
    if (record_end > data_end) {
        increment_telemetry_count(tls_hello_record_longer_than_skb);
    }

    tls_hello_status_t status;
    if (is_client_hello) {
        // is_valid_tls_hello checked that the random is in the packet. Its first bytes can be a timestamp in TLS 1.2
        // and earlier (RFC 5246 Section 7.4.1.2), so its last ones tell handshakes apart.
        __u32 client_random;
        if (bpf_skb_load_bytes(skb, offset + PROTOCOL_VERSION_LENGTH + RANDOM_LENGTH - sizeof(client_random), &client_random, sizeof(client_random)) < 0) {
            return TLS_HELLO_MALFORMED;
        }
        if (client_random != wrapper->client_random) {
            wrapper->info.chosen_version = 0;
            wrapper->info.cipher_suite = 0;
            wrapper->info.offered_versions = 0;
            wrapper->info.key_exchange_group = 0;
            wrapper->info.dhe_prime_size = 0;
            wrapper->info.alert_description = 0;
            wrapper->flags = 0;
            wrapper->encrypted_sides = 0;
            wrapper->info.offered_pq_groups = 0;
            wrapper->client_random = client_random;
        } else if (wrapper->flags & TLS_TAGS_CLIENT_HELLO_PARSED) {
            // This handshake's ClientHello was already parsed whole: this is a retransmit, a copy seen on another
            // interface, or the one that answers a HelloRetryRequest, which offers the same versions and groups (RFC
            // 8446 Section 4.1.2). Parsing it again would only OR the same bits into the tags.
            count_tls_hello_status(TLS_HELLO_PARSED);
            return TLS_HELLO_PARSED;
        }
        status = parse_client_hello(skb, offset, hello_end, data_end, &wrapper->info, groups, resume);
        // A ClientHello that ends in this packet was read whole: supported_groups is read wherever it is.
        if (status == TLS_HELLO_PARSED && hello_end <= data_end) {
            wrapper->flags |= TLS_TAGS_CLIENT_HELLO_PARSED;
        }
    } else {
        const __u16 cipher_suite = wrapper->info.cipher_suite;
        bool retry_request = false;
        status = parse_server_hello(skb, offset, hello_end, data_end, wrapper, resume, &retry_request);
        // Another handshake's ServerHello (see parse_server_hello) gets its own server flight walk.
        if (wrapper->info.cipher_suite != cipher_suite) {
            wrapper->flags &= ~TLS_TAGS_SERVER_FLIGHT_WALKED;
        }
        // A hello that stops early is still a ServerHello; one with lengths that don't add up isn't.
        if (status != TLS_HELLO_MALFORMED) {
            wrapper->flags |= retry_request ? TLS_SERVER_HELLO_SEEN_ANY : TLS_SERVER_HELLO_SEEN_ANY | TLS_SERVER_HELLO_SEEN_FINAL;
        }
    }
    // The next segment must continue the same record: a hello split across records has a record header in the middle
    // of its extensions.
    if (hello_end > record_end) {
        resume->mode = TLS_HELLO_RESUME_NONE;
    }
    if (resume->mode != TLS_HELLO_RESUME_NONE) {
        resume->server_hello = !is_client_hello;
        increment_telemetry_count(tls_hello_continued);
        return status;
    }
    count_tls_hello_status(status);
    return status;
}

// TLS 1.0 to 1.2 ServerKeyExchange
//
// In TLS 1.0 to 1.2 the key exchange parameters of a (EC)DHE cipher suite are in the ServerKeyExchange, which follows
// the ServerHello and the Certificate (RFC 2246, RFC 4346 and RFC 5246 Section 7.3, RFC 4492 Section 5.4), usually
// a few KB into the server flight. The walk below reads only record and handshake headers and skips everything else,
// so it works whether the server sends one record per message or several messages per record, and whatever the
// segment boundaries split.

#define TLS_HANDSHAKE_SERVER_KEY_EXCHANGE 12
#define TLS_HANDSHAKE_SERVER_HELLO_DONE   14

// ECParameters curve types (RFC 8422 Section 5.4)
#define TLS_EC_CURVE_TYPE_EXPLICIT_PRIME 1
#define TLS_EC_CURVE_TYPE_EXPLICIT_CHAR2 2
#define TLS_EC_CURVE_TYPE_NAMED_CURVE    3
// NamedCurve code points that stand for explicit curves (RFC 8422 Section 5.1.1)
#define TLS_GROUP_ARBITRARY_EXPLICIT_PRIME 0xFF01
#define TLS_GROUP_ARBITRARY_EXPLICIT_CHAR2 0xFF02

// A handshake header and the start of a ServerKeyExchange are both read as 4 bytes. A ServerKeyExchange is longer:
// ECDHE has curve_type(1) + named_curve(2) + public key length(1) + key, DHE has dh_p length(2) + dh_p + dh_g...
#define TLS_FLIGHT_FIELD_LENGTH 4

// Steps of the walk per segment. A step reads a header or skips to the end of a message, record or segment. A
// flight in one segment takes 4 to 9 steps. Each step is about 230 instructions, and the program must stay under
// the 4,096 instructions that kernels before 5.2 allow.
#define TLS_FLIGHT_MAX_STEPS 12
// Times the walk tail-calls itself to go on in the same packet once its steps are used up. A packet that GRO or TSO
// merged can hold a whole flight, and short records take two steps each.
#define TLS_FLIGHT_MAX_REENTRIES 4
// The ServerKeyExchange must start within this many bytes after the ServerHello
#define TLS_FLIGHT_MAX_BYTES 16384
// Segments of the server flight walked, the ServerHello's included
#define TLS_FLIGHT_MAX_SEGMENTS 16

typedef enum {
    TLS_KEY_EXCHANGE_NONE,
    TLS_KEY_EXCHANGE_ECDHE,
    TLS_KEY_EXCHANGE_DHE,
} tls_key_exchange_t;

// What the walk reads next, once the record header, if any, is read
typedef enum {
    TLS_FLIGHT_MSG_HEADER,
    TLS_FLIGHT_SKIP,
    TLS_FLIGHT_SKE,
} tls_flight_phase_t;

typedef enum {
    // Still walking: only seen inside tls_flight_walk
    TLS_FLIGHT_WALKING,
    // Reached the end of the segment: the walk goes on in the next one
    TLS_FLIGHT_CONTINUES,
    TLS_FLIGHT_PARSED,
    // The flight has no ServerKeyExchange: a resumed session, or a static key exchange
    TLS_FLIGHT_ABSENT,
    // A segment is missing
    TLS_FLIGHT_TRUNCATED,
    // Too many steps, bytes or segments
    TLS_FLIGHT_LIMIT,
    TLS_FLIGHT_MALFORMED,
    // The steps for one call are used up before the end of the packet: the walk goes on in the same packet
    TLS_FLIGHT_OUT_OF_STEPS,
} tls_flight_status_t;

// tls12_key_exchange tells whether a TLS 1.0 to 1.2 cipher suite has an ECDHE or DHE ServerKeyExchange, anonymous
// ones included, which start it with the same parameters. It lists the same suites as darwinTLS12KeyExchange. PSK
// suites are left out, as their ServerKeyExchange starts with a PSK identity hint.
static __always_inline tls_key_exchange_t tls12_key_exchange(__u16 cipher_suite) {
    switch (cipher_suite) {
    // ECDHE_ECDSA, ECDHE_RSA and ECDH_anon with NULL, RC4, 3DES, AES-128 and AES-256 (RFC 8422)
    case 0xC006: case 0xC007: case 0xC008: case 0xC009: case 0xC00A:
    case 0xC010: case 0xC011: case 0xC012: case 0xC013: case 0xC014:
    case 0xC015: case 0xC016: case 0xC017: case 0xC018: case 0xC019:
    // AES with SHA-2 and GCM (RFC 5289)
    case 0xC023: case 0xC024: case 0xC027: case 0xC028:
    case 0xC02B: case 0xC02C: case 0xC02F: case 0xC030:
    // ARIA (RFC 6209)
    case 0xC048: case 0xC049: case 0xC04C: case 0xC04D:
    case 0xC05C: case 0xC05D: case 0xC060: case 0xC061:
    // Camellia (RFC 6367)
    case 0xC072: case 0xC073: case 0xC076: case 0xC077:
    case 0xC086: case 0xC087: case 0xC08A: case 0xC08B:
    // AES-CCM (RFC 7251)
    case 0xC0AC: case 0xC0AD: case 0xC0AE: case 0xC0AF:
    // ChaCha20-Poly1305 (RFC 7905)
    case 0xCCA8: case 0xCCA9:
        return TLS_KEY_EXCHANGE_ECDHE;
    // DHE_DSS, DHE_RSA and DH_anon with export, RC4, DES and 3DES (RFC 4346)
    case 0x0011: case 0x0012: case 0x0013: case 0x0014: case 0x0015: case 0x0016:
    case 0x0017: case 0x0018: case 0x0019: case 0x001A: case 0x001B:
    // AES (RFC 5246, RFC 5288)
    case 0x0032: case 0x0033: case 0x0034: case 0x0038: case 0x0039: case 0x003A:
    case 0x0040: case 0x0067: case 0x006A: case 0x006B: case 0x006C: case 0x006D:
    case 0x009E: case 0x009F: case 0x00A2: case 0x00A3: case 0x00A6: case 0x00A7:
    // Camellia (RFC 5932, RFC 6367)
    case 0x0044: case 0x0045: case 0x0046: case 0x0087: case 0x0088: case 0x0089:
    case 0x00BD: case 0x00BE: case 0x00BF: case 0x00C3: case 0x00C4: case 0x00C5:
    case 0xC07C: case 0xC07D: case 0xC080: case 0xC081: case 0xC084: case 0xC085:
    // SEED (RFC 4162)
    case 0x0099: case 0x009A: case 0x009B:
    // ARIA (RFC 6209)
    case 0xC042: case 0xC043: case 0xC044: case 0xC045: case 0xC046: case 0xC047:
    case 0xC052: case 0xC053: case 0xC056: case 0xC057: case 0xC05A: case 0xC05B:
    // AES-CCM (RFC 6655)
    case 0xC09E: case 0xC09F: case 0xC0A2: case 0xC0A3:
    // ChaCha20-Poly1305 (RFC 7905)
    case 0xCCAA:
        return TLS_KEY_EXCHANGE_DHE;
    default:
        return TLS_KEY_EXCHANGE_NONE;
    }
}

// parse_server_key_exchange reads the first TLS_FLIGHT_FIELD_LENGTH bytes of a ServerKeyExchange, as a big-endian
// field, into found.
// ECDHE (RFC 8422 Section 5.4): curve_type(1), then for a named curve the NamedCurve(2), which goes to
// key_exchange_group. Explicit curves are reported as the code points that stand for them.
// DHE (RFC 5246 Section 7.4.3): the length(2) of dh_p, in bytes, which must fit in the message of length msg_length,
// then its first byte. Without a leading zero byte, the length goes to dhe_prime_size in 64-bit units, rounded down,
// as darwin_packet_analyzer.go computes it. It counts bytes, not bits: a 1020-bit prime in 128 bytes is reported as
// 1024 bits, while a 1000-bit prime in 125 bytes is reported as 960. A prime shorter than 8 bytes is malformed, and one
// of 2,048 bytes or more, too large for the byte, is left unknown.
static __always_inline tls_flight_status_t parse_server_key_exchange(__u32 field, __u32 msg_length, __u8 key_exchange, tls_info_t *found) {
    if (key_exchange == TLS_KEY_EXCHANGE_ECDHE) {
        __u16 group = 0;
        switch (field >> 24) {
        case TLS_EC_CURVE_TYPE_NAMED_CURVE:
            group = (field >> 8) & 0xFFFF;
            break;
        case TLS_EC_CURVE_TYPE_EXPLICIT_PRIME:
            group = TLS_GROUP_ARBITRARY_EXPLICIT_PRIME;
            break;
        case TLS_EC_CURVE_TYPE_EXPLICIT_CHAR2:
            group = TLS_GROUP_ARBITRARY_EXPLICIT_CHAR2;
            break;
        }
        if (group == 0) {
            return TLS_FLIGHT_MALFORMED;
        }
        found->key_exchange_group = group;
        return TLS_FLIGHT_PARSED;
    }

    __u32 prime_length = field >> 16;
    if (prime_length == 0 || prime_length + 2 > msg_length) {
        return TLS_FLIGHT_MALFORMED;
    }
    if (((field >> 8) & 0xFF) == 0) {
        prime_length--;
    }
    __u32 units = prime_length / 8;
    if (units == 0) {
        return TLS_FLIGHT_MALFORMED;
    }
    if (units <= 0xFF) {
        found->dhe_prime_size = units;
    }
    return TLS_FLIGHT_PARSED;
}

// tls_flight_record_header moves the walk into the record whose header was just read.
static __always_inline tls_flight_status_t tls_flight_record_header(tls_flight_progress_t *flight, __u8 content_type, __u16 version, __u16 length) {
    flight->rec_read = 0;
    // An abbreviated handshake goes on with ChangeCipherSpec, and a server can end the handshake with an alert.
    if (content_type != TLS_HANDSHAKE) {
        return TLS_FLIGHT_ABSENT;
    }
    if (!is_valid_tls_version(version) || length == 0 || length > TLS_MAX_PAYLOAD_LENGTH) {
        return TLS_FLIGHT_MALFORMED;
    }
    flight->record_remaining = length;
    return TLS_FLIGHT_WALKING;
}

// tls_flight_field acts on a handshake header, or on the start of the ServerKeyExchange, once all its bytes are read.
static __always_inline tls_flight_status_t tls_flight_field(tls_flight_progress_t *flight, tls_info_t *found) {
    __u32 field = flight->hs_acc;
    flight->hs_read = 0;
    if (flight->phase == TLS_FLIGHT_SKE) {
        return parse_server_key_exchange(field, flight->msg_remaining, flight->key_exchange, found);
    }

    __u32 length = field & 0xFFFFFF;
    switch (field >> 24) {
    case TLS_HANDSHAKE_SERVER_KEY_EXCHANGE:
        if (length < TLS_FLIGHT_FIELD_LENGTH) {
            return TLS_FLIGHT_MALFORMED;
        }
        flight->msg_remaining = length;
        flight->phase = TLS_FLIGHT_SKE;
        return TLS_FLIGHT_WALKING;
    case TLS_HANDSHAKE_SERVER_HELLO_DONE:
        return TLS_FLIGHT_ABSENT;
    }
    if (length != 0) {
        flight->msg_remaining = length;
        flight->phase = TLS_FLIGHT_SKIP;
    }
    return TLS_FLIGHT_WALKING;
}

// tls_flight_walk walks the server flight in the packet from *offset, which it moves as it goes, until it finds the
// ServerKeyExchange, which it parses into found, or reaches the end of the packet.
// Each step skips to the end of a message, record or packet, or reads as much as the packet (and, inside a record,
// the record) holds of a record header, a handshake header or the start of the ServerKeyExchange. A header split
// by the end of a segment or record is accumulated in flight across the boundary.
// flight and offset must point to map memory: each step reloads them, so that neither the compiler nor the verifier
// specializes the code that follows for what the previous step found, which would make both grow with each step.
static __always_inline tls_flight_status_t tls_flight_walk(struct __sk_buff *skb, tls_flight_progress_t *flight, __u32 *offset, __u32 data_end, tls_info_t *found) {
    tls_flight_status_t status = TLS_FLIGHT_WALKING;

    #pragma unroll(TLS_FLIGHT_MAX_STEPS)
    for (int i = 0; i < TLS_FLIGHT_MAX_STEPS; i++) {
        barrier();
        __u32 off = *offset;
        if (off >= data_end) {
            break;
        }
        if (flight->walked >= TLS_FLIGHT_MAX_BYTES) {
            status = TLS_FLIGHT_LIMIT;
            break;
        }
        __u32 available = data_end - off;
        bool in_record_header = flight->record_remaining == 0;
        __u32 taken;

        if (!in_record_header && flight->phase == TLS_FLIGHT_SKIP) {
            taken = available;
            if (taken > flight->record_remaining) {
                taken = flight->record_remaining;
            }
            if (taken > flight->msg_remaining) {
                taken = flight->msg_remaining;
            }
            flight->record_remaining -= taken;
            flight->msg_remaining -= taken;
            if (flight->msg_remaining == 0) {
                flight->phase = TLS_FLIGHT_MSG_HEADER;
            }
        } else {
            __u32 wanted;
            if (in_record_header) {
                wanted = sizeof(tls_record_header_t) - flight->rec_read;
            } else {
                wanted = TLS_FLIGHT_FIELD_LENGTH - flight->hs_read;
                if (available > flight->record_remaining) {
                    available = flight->record_remaining;
                }
            }
            taken = wanted < available ? wanted : available;
            // From 1 to 5 bytes. The mask lets the verifier bound the read to the buffer.
            barrier_var(taken);
            taken = ((taken - 1) & 7) + 1;
            __u64 buffer = 0;
            if (bpf_skb_load_bytes(skb, off, &buffer, taken) < 0) {
                status = TLS_FLIGHT_TRUNCATED;
                break;
            }
            __u64 bytes = bpf_be64_to_cpu(buffer) >> (64 - 8 * taken);
            if (in_record_header) {
                __u64 header = flight->rec_acc << (8 * taken) | bytes;
                flight->rec_acc = header;
                flight->rec_read += taken;
                if (flight->rec_read >= sizeof(tls_record_header_t)) {
                    status = tls_flight_record_header(flight, header >> 32, header >> 16, header);
                }
            } else {
                flight->hs_acc = (__u64)flight->hs_acc << (8 * taken) | bytes;
                flight->hs_read += taken;
                flight->record_remaining -= taken;
                if (flight->hs_read >= TLS_FLIGHT_FIELD_LENGTH) {
                    status = tls_flight_field(flight, found);
                }
            }
        }

        *offset = off + taken;
        flight->walked += taken;
        if (status != TLS_FLIGHT_WALKING) {
            break;
        }
    }

    if (status == TLS_FLIGHT_WALKING) {
        // The last step may have read the end of the packet.
        status = *offset >= data_end ? TLS_FLIGHT_CONTINUES : TLS_FLIGHT_OUT_OF_STEPS;
    }
    return status;
}

#endif // __TLS_H
