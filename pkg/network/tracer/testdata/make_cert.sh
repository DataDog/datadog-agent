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
