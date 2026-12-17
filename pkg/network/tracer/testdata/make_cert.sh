#!/bin/sh 
set -e

# Absolute path to this script, e.g. /home/user/bin/foo.sh
SCRIPT=$(readlink -f "$0")
# Absolute path this script is in, thus /home/user/bin
SCRIPTPATH=$(dirname "$SCRIPT")

cd "$SCRIPTPATH"

openssl req -x509 -newkey rsa:2048 -keyout example.com.key -out example.com.crt -sha256 -days 400 -nodes -subj "/CN=example.com" \
 -addext "subjectAltName=DNS:example.com"

# ECDSA P-256 leaf issued by an ECDSA P-384 CA; ecdsa-chain.crt holds the leaf followed by the CA
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-384 -keyout ecdsa-ca.key -out ecdsa-ca.crt -sha384 -days 3650 -nodes \
 -subj "/CN=Example ECDSA CA" -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -keyout ecdsa-chain.key -out ecdsa-leaf.csr -nodes -subj "/CN=ecdsa.example.com"
printf "subjectAltName=DNS:ecdsa.example.com\nkeyUsage=critical,digitalSignature\nbasicConstraints=critical,CA:FALSE\n" > ecdsa-leaf.ext
openssl x509 -req -in ecdsa-leaf.csr -CA ecdsa-ca.crt -CAkey ecdsa-ca.key -sha384 -days 3650 -set_serial 0x5eed -extfile ecdsa-leaf.ext -out ecdsa-leaf.crt
cat ecdsa-leaf.crt ecdsa-ca.crt > ecdsa-chain.crt
rm ecdsa-ca.key ecdsa-ca.crt ecdsa-leaf.csr ecdsa-leaf.ext ecdsa-leaf.crt

# issue <name> <subject> <keyopts> <issuer name or "self"> <digest options> <serial> <extensions> [days]
# writes <name>.crt and <name>.key, signed by <issuer>.crt/<issuer>.key
issue() {
  printf "%b" "$7" > "$1.ext"
  # shellcheck disable=SC2086
  openssl req -new -newkey $3 -nodes -keyout "$1.key" -subj "$2" -out "$1.csr"
  if [ "$4" = self ]; then
    signer="-key $1.key"
  else
    signer="-CA $4.crt -CAkey $4.key"
  fi
  # shellcheck disable=SC2086
  openssl x509 -req -in "$1.csr" $signer $5 -days "${8:-3650}" -set_serial "$6" -extfile "$1.ext" -out "$1.crt"
  rm "$1.csr" "$1.ext"
}
CA_EXT="basicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid\n"
leaf_ext() {
  printf "subjectAltName=DNS:%s\nkeyUsage=critical,digitalSignature\nbasicConstraints=critical,CA:FALSE\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid\n" "$1"
}

# ECDSA P-256 leaf, ECDSA P-384 intermediate signed with RSA-PSS, RSA-3072 root; all three are sent
issue chain-root "/CN=Example Chain Root" rsa:3072 self -sha384 0x0a01 "$CA_EXT"
issue chain-int "/CN=Example Chain Intermediate" "ec -pkeyopt ec_paramgen_curve:P-384" chain-root \
  "-sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_pss_saltlen:32" 0x0a02 "${CA_EXT}basicConstraints=critical,CA:TRUE,pathlen:0\n"
issue chain-leaf "/CN=chain.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" chain-int -sha384 0x0a03 "$(leaf_ext chain.example.com)"
mv chain-leaf.key deep-chain.key
cat chain-leaf.crt chain-int.crt chain-root.crt > deep-chain.crt

# self-signed CA certificate used as the server certificate
issue ca-leaf "/CN=ca-leaf.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" self -sha256 0x0b01 \
  "subjectAltName=DNS:ca-leaf.example.com\n$CA_EXT"

# leaf, int2 and int1 sent without their root, so every certificate has a different AKI
issue noroot-root "/CN=Example No Root Root" rsa:2048 self -sha256 0x0c01 "$CA_EXT"
issue noroot-int1 "/CN=Example No Root Int1" "ec -pkeyopt ec_paramgen_curve:P-384" noroot-root -sha256 0x0c02 "$CA_EXT"
issue noroot-int2 "/CN=Example No Root Int2" "ec -pkeyopt ec_paramgen_curve:P-256" noroot-int1 -sha384 0x0c03 "$CA_EXT"
issue noroot-leaf "/CN=noroot.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" noroot-int2 -sha256 0x0c04 "$(leaf_ext noroot.example.com)"
mv noroot-leaf.key noroot-chain.key
cat noroot-leaf.crt noroot-int2.crt noroot-int1.crt > noroot-chain.crt

# leaf and four intermediates without their root, more CAs than the chain array holds
issue long-root "/CN=Example Long Root" "ec -pkeyopt ec_paramgen_curve:P-256" self -sha256 0x0d01 "$CA_EXT"
issue long-int1 "/CN=Example Long Int1" rsa:2048 long-root -sha256 0x0d02 "$CA_EXT"
issue long-int2 "/CN=Example Long Int2" "ec -pkeyopt ec_paramgen_curve:P-384" long-int1 -sha256 0x0d03 "$CA_EXT"
issue long-int3 "/CN=Example Long Int3" "ec -pkeyopt ec_paramgen_curve:P-256" long-int2 -sha384 0x0d04 "$CA_EXT"
issue long-int4 "/CN=Example Long Int4" "ec -pkeyopt ec_paramgen_curve:P-256" long-int3 -sha256 0x0d05 "$CA_EXT"
issue long-leaf "/CN=long.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" long-int4 -sha256 0x0d06 "$(leaf_ext long.example.com)"
mv long-leaf.key long-chain.key
cat long-leaf.crt long-int4.crt long-int3.crt long-int2.crt long-int1.crt > long-chain.crt

# leaf, intermediate, and a root without an AKI, all sent: the top AKI stays the intermediate's
issue noaki-root "/CN=Example No AKI Root" "ec -pkeyopt ec_paramgen_curve:P-384" self -sha384 0x0f01 \
  "basicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=none\n"
issue noaki-int "/CN=Example No AKI Int" "ec -pkeyopt ec_paramgen_curve:P-256" noaki-root -sha384 0x0f02 "$CA_EXT"
issue noaki-leaf "/CN=noaki.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" noaki-int -sha256 0x0f03 "$(leaf_ext noaki.example.com)"
mv noaki-leaf.key noaki-chain.key
cat noaki-leaf.crt noaki-int.crt noaki-root.crt > noaki-chain.crt
rm noaki-root.* noaki-int.* noaki-leaf.crt

# leaf, an intermediate the parser rejects (its serial is 21 octets, past RFC 5280's 20), and a root
LONG_SERIAL=0x0102030405060708090a0b0c0d0e0f1011121314
issue lsint-root "/CN=Example Long Serial Int Root" "ec -pkeyopt ec_paramgen_curve:P-384" self -sha384 0x1101 "$CA_EXT"
issue lsint-int "/CN=Example Long Serial Int" "ec -pkeyopt ec_paramgen_curve:P-256" lsint-root -sha384 "${LONG_SERIAL}15" "$CA_EXT"
issue lsint-leaf "/CN=lsint.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" lsint-int -sha256 0x1103 "$(leaf_ext lsint.example.com)"
mv lsint-leaf.key longserial-int-chain.key
cat lsint-leaf.crt lsint-int.crt lsint-root.crt > longserial-int-chain.crt
rm lsint-root.* lsint-int.* lsint-leaf.crt

# a leaf the parser rejects (its serial is 21 octets), then its intermediate and root
issue lsleaf-root "/CN=Example Long Serial Leaf Root" "ec -pkeyopt ec_paramgen_curve:P-384" self -sha384 0x1201 "$CA_EXT"
issue lsleaf-int "/CN=Example Long Serial Leaf Int" "ec -pkeyopt ec_paramgen_curve:P-256" lsleaf-root -sha384 0x1202 "$CA_EXT"
issue lsleaf-leaf "/CN=lsleaf.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" lsleaf-int -sha256 "${LONG_SERIAL}16" "$(leaf_ext lsleaf.example.com)"
mv lsleaf-leaf.key longserial-leaf-chain.key
cat lsleaf-leaf.crt lsleaf-int.crt lsleaf-root.crt > longserial-leaf-chain.crt
rm lsleaf-root.* lsleaf-int.* lsleaf-leaf.crt

# leaf, intermediate, and root valid past 2049, so their notAfter is a GeneralizedTime
issue gt-root "/CN=Example GenTime Root" "ec -pkeyopt ec_paramgen_curve:P-384" self -sha384 0x1501 "$CA_EXT" 10000
issue gt-int "/CN=Example GenTime Int" "ec -pkeyopt ec_paramgen_curve:P-256" gt-root -sha384 0x1502 "$CA_EXT" 10000
issue gt-leaf "/CN=gentime.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" gt-int -sha256 0x1503 "$(leaf_ext gentime.example.com)" 10000
mv gt-leaf.key gentime-chain.key
cat gt-leaf.crt gt-int.crt gt-root.crt > gentime-chain.crt
rm gt-root.* gt-int.* gt-leaf.crt

# two leaves, both CA:FALSE, then their intermediate: the second leaf is sent in the first one's
# chain, so it is reported as a chain entry, not as the leaf
issue twoleaf-root "/CN=Example Two Leaf Root" "ec -pkeyopt ec_paramgen_curve:P-384" self -sha384 0x1301 "$CA_EXT"
issue twoleaf-int "/CN=Example Two Leaf Int" "ec -pkeyopt ec_paramgen_curve:P-256" twoleaf-root -sha384 0x1302 "$CA_EXT"
issue twoleaf-a "/CN=twoleaf-a.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" twoleaf-int -sha256 0x1303 "$(leaf_ext twoleaf-a.example.com)"
issue twoleaf-b "/CN=twoleaf-b.example.com" rsa:2048 twoleaf-int -sha256 0x1304 "$(leaf_ext twoleaf-b.example.com)"
mv twoleaf-a.key two-leaf-chain.key
cat twoleaf-a.crt twoleaf-b.crt twoleaf-int.crt > two-leaf-chain.crt
rm twoleaf-root.* twoleaf-int.* twoleaf-a.crt twoleaf-b.*

# leaf, intermediate, and root of the case that serializes its leaf again after the flight; no other
# case uses this leaf, so only that case stores a flight under its ID
issue again-root "/CN=Example Again Root" "ec -pkeyopt ec_paramgen_curve:P-384" self -sha384 0x1401 "$CA_EXT"
issue again-int "/CN=Example Again Int" "ec -pkeyopt ec_paramgen_curve:P-256" again-root -sha384 0x1402 "$CA_EXT"
issue again-leaf "/CN=again.example.com" rsa:2048 again-int -sha256 0x1403 "$(leaf_ext again.example.com)"
mv again-leaf.key again-chain.key
cat again-leaf.crt again-int.crt again-root.crt > again-chain.crt
rm again-root.* again-int.* again-leaf.crt

# CA that issues the client certificate of the mTLS test
issue mtls-client-ca "/CN=Example mTLS Client CA" "ec -pkeyopt ec_paramgen_curve:P-256" self -sha256 0x0e01 "$CA_EXT"
issue mtls-client "/CN=client.example.com" "ec -pkeyopt ec_paramgen_curve:P-256" mtls-client-ca -sha256 0x0e02 \
  "keyUsage=critical,digitalSignature\nextendedKeyUsage=clientAuth\nbasicConstraints=critical,CA:FALSE\n"
rm mtls-client-ca.key

rm chain-*.crt chain-*.key
rm noroot-root.* noroot-int*.* noroot-leaf.crt long-root.* long-int*.* long-leaf.crt

# certificates the server serializes after its own: late-v1.der is the v1 certificate of the
# parser tests (pkg/network/ebpf/c/protocols/tls/tls-certs-tests/v1.der), late-longserial.der
# has a 21-octet serial, which the parser rejects, late-again-leaf.der is the leaf of
# again-chain.crt, and late-chain-leaf.der and late-chain-int.der are the second leaf and the
# intermediate of two-leaf-chain.crt, which no case uses as its server's leaf, and late-p256.der is
# the P-256 certificate of the parser tests, which no other case uses
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout late.key -subj "/CN=late.example" -out late.csr
printf "subjectKeyIdentifier=none\nauthorityKeyIdentifier=none\n" > late.ext
openssl x509 -req -in late.csr -key late.key -set_serial 0x0102030405060708090a0b0c0d0e0f101112131410 -sha256 \
  -days 3650 -extfile late.ext -outform DER -out late-longserial.der
cp ../../ebpf/c/protocols/tls/tls-certs-tests/v1.der late-v1.der
cp ../../ebpf/c/protocols/tls/tls-certs-tests/p256.der late-p256.der
openssl x509 -in again-chain.crt -outform DER -out late-again-leaf.der
openssl crl2pkcs7 -nocrl -certfile two-leaf-chain.crt | openssl pkcs7 -print_certs > two-leaf-chain.pem
awk '/BEGIN/{c++} c==2' two-leaf-chain.pem | openssl x509 -outform DER -out late-chain-leaf.der
awk '/BEGIN/{c++} c==3' two-leaf-chain.pem | openssl x509 -outform DER -out late-chain-int.der
rm two-leaf-chain.pem
rm late.key late.csr late.ext
