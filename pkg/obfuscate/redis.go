// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"slices"
	"strconv"
	"strings"
)

// redisTruncationMark is used as suffix by tracing libraries to indicate that a
// command was truncated.
const redisTruncationMark = "..."

const maxRedisNbCommands = 3

// Redis commands consisting in 2 words
var redisCompoundCommandSet = map[string]bool{
	"CLIENT": true, "CLUSTER": true, "COMMAND": true, "CONFIG": true, "DEBUG": true, "SCRIPT": true,
}

// QuantizeRedisString returns a quantized version of a Redis query.
//
// TODO(gbbr): Refactor this method to use the tokenizer and
// remove "compactWhitespaces". This method is buggy when commands
// contain quoted strings with newlines.
func (*Obfuscator) QuantizeRedisString(query string) string {
	query = compactWhitespaces(query)

	var resource strings.Builder
	truncated := false
	nbCmds := 0

	for len(query) > 0 && nbCmds < maxRedisNbCommands {
		var rawLine string

		// Read the next command
		idx := strings.IndexByte(query, '\n')
		if idx == -1 {
			rawLine = query
			query = ""
		} else {
			rawLine = query[:idx]
			query = query[idx+1:]
		}

		line := strings.Trim(rawLine, " ")
		if len(line) == 0 {
			continue
		}

		// Parse arguments
		args := strings.SplitN(line, " ", 3)

		if strings.HasSuffix(args[0], redisTruncationMark) {
			truncated = true
			continue
		}

		command := strings.ToUpper(args[0])

		if redisCompoundCommandSet[command] && len(args) > 1 {
			if strings.HasSuffix(args[1], redisTruncationMark) {
				truncated = true
				continue
			}

			command += " " + strings.ToUpper(args[1])
		}

		// Write the command representation
		resource.WriteByte(' ')
		resource.WriteString(command)

		nbCmds++
		truncated = false
	}

	if nbCmds == maxRedisNbCommands || truncated {
		resource.WriteString(" ...")
	}

	return strings.Trim(resource.String(), " ")
}

// ObfuscateRedisString obfuscates the given Redis command.
func (*Obfuscator) ObfuscateRedisString(rediscmd string) string {
	t := newRedisTokenizer([]byte(rediscmd))
	var (
		str  strings.Builder
		cmd  string
		args []string
	)
	for {
		tok, typ, done := t.scan()
		switch typ {
		case redisTokenCommand:
			// new command starting
			if cmd != "" {
				// a previous command was buffered, obfuscate it
				obfuscateRedisCmd(&str, cmd, args...)
				str.WriteByte('\n')
			}
			cmd = tok
			args = args[:0]
		case redisTokenArgument:
			args = append(args, tok)
		}
		if done {
			// last command
			obfuscateRedisCmd(&str, cmd, args...)
			break
		}
	}
	return str.String()
}

func obfuscateRedisCmd(out *strings.Builder, cmd string, args ...string) {
	out.WriteString(cmd)
	if len(args) == 0 {
		return
	}
	out.WriteByte(' ')

	switch strings.ToUpper(cmd) {
	case "AUTH", "MIGRATE", "HELLO":
		// Obfuscate everything after command
		// • AUTH password
		// • MIGRATE host port key|"" destination-db timeout [COPY] [REPLACE] [AUTH password] [AUTH2 username password] [KEYS key [key ...]]
		// • HELLO [protover [AUTH username password] [SETNAME clientname]]
		if len(args) > 0 {
			args[0] = "?"
			args = args[:1]
		}

	case "ACL":
		// Obfuscate all arguments after the subcommand
		// • ACL SETUSER username on >password ~keys &channels +commands
		// • ACL GETUSER username
		// • ACL DELUSER username [username ...]
		// • ACL LIST
		// • ACL WHOAMI
		if len(args) > 1 {
			args[1] = "?"
			args = args[:2]
		}

	case "CLIENT":
		// Obfuscate the username of the USER and NOT-USER filters, like ACL does.
		// • CLIENT KILL ip:port
		// • CLIENT KILL [ID client-id] [TYPE type] [USER username] [ADDR ip:port] [LADDR ip:port] [SKIPME yes|no] [MAXAGE maxage] ...
		// • CLIENT LIST [TYPE type] [ID client-id [client-id ...]]
		// Valkey adds more filters to both: ID and NOT-ID take several client
		// IDs, NOT-USER takes a username, and CLIENT LIST takes USER too.
		// • CLIENT KILL|LIST [ID client-id [client-id ...]] [USER username] [NOT-ID client-id [client-id ...]] [NOT-USER username] ...
		// Filters aren't read as pairs, since a filter can take several
		// values. The argument after every USER and NOT-USER is obfuscated
		// instead, so that a malformed filter can't hide the username that
		// follows.
		switch strings.ToUpper(args[0]) {
		case "KILL", "LIST":
			afterUser := false
			for i := 1; i < len(args); i++ {
				// read the original argument before obfuscating it, so that a
				// value spelled like USER, like a client named "user", can't
				// hide the USER filter that follows it.
				arg := strings.ToUpper(args[i])
				if afterUser {
					args[i] = "?"
				}
				afterUser = arg == "USER" || arg == "NOT-USER"
			}
		}

	case "CLUSTER":
		// Obfuscate everything after the first AUTH of the MIGRATESLOTS sub-command.
		// • CLUSTER MIGRATESLOTS SLOTSRANGE start-slot end-slot [start-slot end-slot ...] NODE node-id [AUTH username password] [SLOTSRANGE start-slot end-slot [start-slot end-slot ...] NODE node-id [AUTH username password] ...]
		// The migrations that follow are dropped too, so that a password
		// containing spaces can't leak.
		if strings.ToUpper(args[0]) == "MIGRATESLOTS" {
			for i := 1; i+1 < len(args); i++ {
				if strings.ToUpper(args[i]) == "AUTH" {
					args[i+1] = "?"
					args = args[:i+2]
					break
				}
			}
		}

	case "EXEC":
		// Obfuscate the value compared by every IFEQ and IFNE condition.
		// • EXEC [IFEQ key value|IFNE key value|NX nonexisting-key|XX existing-key ...]
	execConditions:
		for i := 0; i < len(args); {
			switch strings.ToUpper(args[i]) {
			case "IFEQ", "IFNE":
				obfuscateRedisArgN(args, i+2)
				i += 3 // condition key value
			case "NX", "XX":
				i += 2 // condition key
			default:
				// Unknown token, likely an unknown condition:
				// fail closed by obfuscating everything from it.
				args[i] = "?"
				args = args[:i+1]
				break execConditions
			}
		}

	case "PHSET", "PHMSET":
		// Obfuscate the value of every field/value pair. Paths are kept, like keys.
		// • PHSET key path [FNX|FXX] FIELDS numfields field value [field value ...]
		// • PHMSET key path FIELDS numfields field value [field value ...] [path FIELDS numfields field value [field value ...] ...]
		i := 2 // skip key and path
		if strings.ToUpper(cmd) == "PHSET" && i < len(args) {
			switch strings.ToUpper(args[i]) {
			case "FNX", "FXX":
				i++
			}
		}
		for i < len(args) {
			// args[i] must be FIELDS. bad is the first argument that doesn't
			// match the syntax, if any.
			bad := -1
			if strings.ToUpper(args[i]) != "FIELDS" {
				bad = i
			} else if i+2 < len(args) {
				// numfields is parsed as 64 bits so that the output doesn't
				// depend on the platform's int size.
				numfields, err := strconv.ParseInt(args[i+1], 10, 64)
				if err != nil || numfields <= 0 || numfields > int64((len(args)-i-2)/2) {
					// numfields is invalid or doesn't match the arguments
					bad = i + 2
				} else {
					end := i + 2 + 2*int(numfields)
					obfuscateRedisArgsStep(args[:end], i+2, 2)
					if end < len(args) && (strings.ToUpper(cmd) == "PHSET" || end+1 == len(args) || strings.ToUpper(args[end+1]) != "FIELDS") {
						// The pairs aren't followed by another "path FIELDS"
						// group, likely because numfields is wrong
						bad = end
					}
					i = end + 1 // skip the path of the next group
				}
			} else {
				break // no pairs
			}
			if bad != -1 {
				// fail closed by obfuscating everything from the bad argument
				args[bad] = "?"
				args = args[:bad+1]
				break
			}
		}

	case "APPEND", "DELIFEQ", "GETSET", "LPOS", "GEORADIUSBYMEMBER", "GEORADIUSBYMEMBER_RO",
		"PUBLISH", "SETNX", "SISMEMBER", "SPUBLISH", "ZRANK", "ZREVRANK", "ZSCORE":
		// Obfuscate 2nd argument:
		// • APPEND key value
		// • DELIFEQ key value
		// • GETSET key value
		// • LPOS key element [RANK rank] [COUNT num-matches] [MAXLEN len]
		// • GEORADIUSBYMEMBER key member radius m|km|ft|mi [WITHCOORD] [WITHDIST] [WITHHASH] [COUNT count] [ASC|DESC] [STORE key] [STOREDIST key]
		// • GEORADIUSBYMEMBER_RO key member radius m|km|ft|mi [WITHCOORD] [WITHDIST] [WITHHASH] [COUNT count] [ASC|DESC]
		// • PUBLISH channel message
		// • SETNX key value
		// • SISMEMBER key member
		// • SPUBLISH shardchannel message
		// • ZRANK key member
		// • ZREVRANK key member
		// • ZSCORE key member
		obfuscateRedisArgN(args, 1)

	case "HSETNX", "LREM", "LSET", "SETBIT", "SETEX", "PSETEX",
		"SETRANGE", "ZINCRBY", "SMOVE", "RESTORE", "RESTORE-ASKING":
		// Obfuscate 3rd argument:
		// • HSETNX key field value
		// • LREM key count value
		// • LSET key index value
		// • SETBIT key offset value
		// • SETEX key seconds value
		// • PSETEX key milliseconds value
		// • SETRANGE key offset value
		// • ZINCRBY key increment member
		// • SMOVE source destination member
		// • RESTORE key ttl serialized-value [REPLACE] [ABSTTL] [IDLETIME seconds] [FREQ frequency]
		// • RESTORE-ASKING key ttl serialized-value [REPLACE] [ABSTTL] [IDLETIME seconds] [FREQ frequency]
		obfuscateRedisArgN(args, 2)

	case "SET":
		// Obfuscate the value, and the value or digest compared by a condition.
		// • SET key value [NX|XX|IFEQ ifeq-value|IFNE ifne-value|IFDEQ ifdeq-digest|IFDNE ifdne-digest] [GET] [EX seconds|PX milliseconds|EXAT unix-time-seconds|PXAT unix-time-milliseconds|KEEPTTL]
		obfuscateRedisArgN(args, 1)
		obfuscateRedisCompareValues(args, 2)

	case "DELEX":
		// Obfuscate the value or digest compared by the condition.
		// • DELEX key [IFEQ ifeq-value|IFNE ifne-value|IFDEQ ifdeq-digest|IFDNE ifdne-digest]
		obfuscateRedisCompareValues(args, 1)

	case "LINSERT":
		// Obfuscate the pivot and the element, which are both list elements:
		// • LINSERT key BEFORE|AFTER pivot element
		obfuscateRedisArgN(args, 2)
		obfuscateRedisArgN(args, 3)

	case "GEOHASH", "GEOPOS", "GEODIST", "LPUSH", "LPUSHX", "RPUSH",
		"RPUSHX", "SREM", "ZREM", "SADD", "SMISMEMBER", "ZMSCORE", "PFADD", "ARINSERT":
		// Obfuscate all arguments after the first one.
		// • GEOHASH key member [member ...]
		// • GEOPOS key member [member ...]
		// • GEODIST key member1 member2 [unit]
		// • LPUSH key value [value ...]
		// • LPUSHX key value [value ...]
		// • RPUSH key value [value ...]
		// • RPUSHX key value [value ...]
		// • SMISMEMBER key member [member ...]
		// • SREM key member [member ...]
		// • ZREM key member [member ...]
		// • SADD key member [member ...]
		// • ZMSCORE key member [member ...]
		// • PFADD key element [element ...]
		// • ARINSERT key value [value ...]
		if len(args) > 1 {
			args[1] = "?"
			args = args[:2]
		}

	case "ARSET", "ARRING":
		// Obfuscate all arguments after the second one.
		// • ARSET key index value [value ...]
		// • ARRING key size value [value ...]
		if len(args) > 2 {
			args[2] = "?"
			args = args[:3]
		}

	case "ECHO", "PING":
		// Obfuscate the message.
		// • ECHO message
		// • PING [message]
		args[0] = "?"
		args = args[:1]

	case "SADDEX", "SEXPIRE", "SEXPIREAT", "SPEXPIRE", "SPEXPIREAT", "SPERSIST",
		"STTL", "SPTTL", "SEXPIRETIME", "SPEXPIRETIME", "ZMOVEMEMBER":
		// Obfuscate all members after the MEMBERS nummembers block.
		// • SADDEX key [MNX|MXX] [EX seconds|PX milliseconds|EXAT unix-time-seconds|PXAT unix-time-milliseconds|KEEPTTL] MEMBERS nummembers member [member ...]
		// • SEXPIRE key seconds [NX|XX|GT|LT] MEMBERS nummembers member [member ...]
		// • SEXPIREAT key unix-time-seconds [NX|XX|GT|LT] MEMBERS nummembers member [member ...]
		// • SPEXPIRE key milliseconds [NX|XX|GT|LT] MEMBERS nummembers member [member ...]
		// • SPEXPIREAT key unix-time-milliseconds [NX|XX|GT|LT] MEMBERS nummembers member [member ...]
		// • SPERSIST key MEMBERS nummembers member [member ...]
		// • STTL key MEMBERS nummembers member [member ...]
		// • SPTTL key MEMBERS nummembers member [member ...]
		// • SEXPIRETIME key MEMBERS nummembers member [member ...]
		// • SPEXPIRETIME key MEMBERS nummembers member [member ...]
		// • ZMOVEMEMBER source destination [NX|XX] MEMBERS num-members member [member ...]
		start := 1 // skip key
		if strings.ToUpper(cmd) == "ZMOVEMEMBER" {
			start = 2 // skip source and destination
		}
		members := -1
		for i := start; i < len(args); i++ {
			if strings.ToUpper(args[i]) == "MEMBERS" {
				members = i + 2 // skip MEMBERS and nummembers
				break
			}
		}
		if members == -1 {
			// No MEMBERS block, likely due to an unknown option:
			// fail closed by obfuscating everything from start.
			members = start
		}
		if members < len(args) {
			args[members] = "?"
			args = args[:members+1]
		}

	case "ARMSET":
		// Every 2nd argument starting from first.
		// • ARMSET key index value [index value ...]
		obfuscateRedisArgsStep(args, 1, 2)

	case "AROP":
		// Obfuscate the value of the MATCH operation.
		// • AROP key start end SUM|MIN|MAX|AND|OR|XOR|MATCH value|USED
		if len(args) > 4 && strings.ToUpper(args[3]) == "MATCH" {
			args[4] = "?"
		}

	case "ARGREP":
		// Obfuscate the string or pattern of every predicate.
		// • ARGREP key start end EXACT string|MATCH string|GLOB pattern|RE pattern [EXACT string|MATCH string|GLOB pattern|RE pattern ...] [AND|OR|LIMIT limit|WITHVALUES|NOCASE ...]
	argrepArgs:
		for i := 3; i < len(args); i++ {
			switch strings.ToUpper(args[i]) {
			case "EXACT", "MATCH", "GLOB", "RE":
				i++
				if i < len(args) {
					args[i] = "?"
				}
			case "LIMIT":
				i++ // limit
			case "AND", "OR", "WITHVALUES", "NOCASE":
				// continue
			default:
				// Unknown token, likely an unknown predicate or option:
				// fail closed by obfuscating everything from it.
				args[i] = "?"
				args = args[:i+1]
				break argrepArgs
			}
		}

	case "HIMPORT":
		// Obfuscate all values of the SET sub-command.
		// • HIMPORT SET key fieldset-name value [value ...]
		if strings.ToUpper(args[0]) == "SET" && len(args) > 3 {
			args[3] = "?"
			args = args[:4]
		}

	case "FUNCTION":
		// Obfuscate the serialized value of the RESTORE sub-command.
		// • FUNCTION RESTORE serialized-value [FLUSH|APPEND|REPLACE]
		// The library code of FUNCTION LOAD is kept on purpose, like the EVAL
		// script: see the EVAL case below.
		if strings.ToUpper(args[0]) == "RESTORE" {
			obfuscateRedisArgN(args, 1)
		}

	case "MODULE":
		// Obfuscate the module arguments and configuration values.
		// • MODULE LOAD path [arg [arg ...]]
		// • MODULE LOADEX path [CONFIG name value [CONFIG name value ...]] [ARGS args [args ...]]
		switch strings.ToUpper(args[0]) {
		case "LOAD":
			if len(args) > 2 {
				args[2] = "?"
				args = args[:3]
			}
		case "LOADEX":
		loadexArgs:
			for i := 2; i < len(args); i++ {
				switch strings.ToUpper(args[i]) {
				case "CONFIG":
					i += 2 // name value
					if i < len(args) {
						args[i] = "?"
					}
				case "ARGS":
					if i+1 < len(args) {
						args[i+1] = "?"
						args = args[:i+2]
					}
					break loadexArgs
				default:
					// Unknown token, likely an unknown option:
					// fail closed by obfuscating everything after the path.
					args[i] = "?"
					args = args[:i+1]
					break loadexArgs
				}
			}
		}

	case "GEOADD":
		// Obfuscating every 3rd argument after potential optional ones.
		// • GEOADD key [NX|XX] [CH] longitude latitude member [longitude latitude member ...]
		i := 1
	geoaddOptions:
		for ; i < len(args); i++ {
			switch strings.ToUpper(args[i]) {
			case "NX", "XX", "CH":
				// continue
			default:
				break geoaddOptions
			}
		}
		obfuscateRedisArgsStep(args, i, 3)

	case "GEOSEARCH", "GEOSEARCHSTORE":
		// Obfuscate the argument following every FROMMEMBER.
		// • GEOSEARCH key <FROMMEMBER member | FROMLONLAT longitude latitude> <BYRADIUS radius unit | BYBOX width height unit> [ASC|DESC] [COUNT count [ANY]] [WITHCOORD] [WITHDIST] [WITHHASH]
		// • GEOSEARCHSTORE destination source <FROMMEMBER member | FROMLONLAT longitude latitude> <BYRADIUS radius unit | BYBOX width height unit> [ASC|DESC] [COUNT count [ANY]] [STOREDIST]
		start := 1 // skip key
		if strings.ToUpper(cmd) == "GEOSEARCHSTORE" {
			start = 2 // skip destination and source
		}
		for i := start; i < len(args)-1; i++ {
			if strings.ToUpper(args[i]) == "FROMMEMBER" {
				i++
				args[i] = "?"
			}
		}

	case "HSET", "HMSET":
		// Every 2nd argument starting from first.
		// • HSET key field value [field value ...]
		// • HMSET key field value [field value ...]
		obfuscateRedisArgsStep(args, 1, 2)

	case "XADD":
		// Every 2nd argument after the entry ID, skipping potential optional ones.
		// • XADD key [NOMKSTREAM] [KEEPREF|DELREF|ACKED] [IDMPAUTO producer-id|IDMP producer-id idempotent-id] [MAXLEN|MINID [=|~] threshold [LIMIT count]] *|id field value [field value ...]
		i := 1
	xaddOptions:
		for i < len(args) {
			switch strings.ToUpper(args[i]) {
			case "NOMKSTREAM", "KEEPREF", "DELREF", "ACKED":
				i++
			case "IDMPAUTO":
				i += 2 // producer-id
			case "IDMP":
				i += 3 // producer-id idempotent-id
			case "MAXLEN", "MINID":
				i++
				if i < len(args) && (args[i] == "=" || args[i] == "~") {
					i++
				}
				i++ // threshold
			case "LIMIT":
				i += 2
			default:
				break xaddOptions
			}
		}
		// args[i] is the entry ID
		if i < len(args) && (len(args)-i-1)%2 != 0 {
			// Field/value pairs are misaligned, likely due to an unknown option:
			// fail closed by obfuscating everything after the key.
			args[1] = "?"
			args = args[:2]
			break
		}
		obfuscateRedisArgsStep(args, i+1, 2)

	case "HSETEX":
		// Every 2nd argument of the numfields field/value pairs. The condition
		// and expiration flags can appear before or after the FIELDS block.
		// • HSETEX key [FNX|FXX] [EX seconds|PX milliseconds|EXAT unix-time-seconds|PXAT unix-time-milliseconds|KEEPTTL] FIELDS numfields field value [field value ...]
		// Valkey also accepts the NX|XX key condition:
		// • HSETEX key [NX|XX] [FNX|FXX] [EX seconds|PX milliseconds|EXAT unix-time-seconds|PXAT unix-time-milliseconds|KEEPTTL] FIELDS numfields field value [field value ...]
		i := skipRedisExpireFlags(args, 1, redisHsetexConditions)
		if i == len(args) {
			// No FIELDS block, so no values.
			break
		}
		if strings.ToUpper(args[i]) != "FIELDS" {
			// Unknown argument, like the SETEX-style "HSETEX key seconds field value"
			// of some other servers: fail closed by obfuscating everything after the key.
			args[1] = "?"
			args = args[:2]
			break
		}
		if i+1 == len(args) {
			break
		}
		// numfields is parsed as 64 bits so that the output doesn't depend on
		// the platform's int size.
		numfields, err := strconv.ParseInt(args[i+1], 10, 64)
		if err != nil || numfields <= 0 {
			// numfields is invalid, likely missing:
			// fail closed by obfuscating everything after it.
			if i+2 < len(args) {
				args[i+2] = "?"
				args = args[:i+3]
			}
			break
		}
		// clamp numfields so that a huge value can't overflow end
		end := min(i+2+2*int(min(numfields, int64(len(args)))), len(args))
		obfuscateRedisArgsStep(args[:end], i+2, 2)
		if end < len(args) && skipRedisExpireFlags(args, end, redisHsetexConditions) < len(args) {
			// Unknown arguments after the pairs, likely because numfields is wrong:
			// fail closed by obfuscating everything after the pairs.
			args[end] = "?"
			args = args[:end+1]
		}

	case "EVAL", "EVAL_RO", "EVALSHA", "EVALSHA_RO", "FCALL", "FCALL_RO":
		// Obfuscate all arguments after the keys.
		// • EVAL script numkeys [key [key ...]] [arg [arg ...]]
		// • EVAL_RO script numkeys [key [key ...]] [arg [arg ...]]
		// • EVALSHA sha1 numkeys [key [key ...]] [arg [arg ...]]
		// • EVALSHA_RO sha1 numkeys [key [key ...]] [arg [arg ...]]
		// • FCALL function numkeys [key [key ...]] [arg [arg ...]]
		// • FCALL_RO function numkeys [key [key ...]] [arg [arg ...]]
		//
		// The script itself is kept on purpose, and so are the script of
		// SCRIPT LOAD and the library code of FUNCTION LOAD. Scripts are code:
		// values are meant to be passed as arguments, which are obfuscated here.
		// Users need the script to tell which one ran, and Redis itself shows
		// scripts unredacted in SLOWLOG and MONITOR. Don't obfuscate them.
		if len(args) < 3 {
			break
		}
		start := 2
		// numkeys is parsed as 64 bits so that the output doesn't depend on
		// the platform's int size.
		if numkeys, err := strconv.ParseInt(args[1], 10, 64); err == nil && numkeys > 0 {
			// clamp numkeys so that a huge value can't overflow start
			start += int(min(numkeys, int64(len(args))))
		}
		if start < len(args) {
			args[start] = "?"
			args = args[:start+1]
		}

	case "MSETEX":
		// Every 2nd argument of the numkeys key/value pairs. The condition and
		// expiration flags that follow can appear in any order.
		// • MSETEX numkeys key value [key value ...] [NX|XX] [EX seconds|PX milliseconds|EXAT unix-time-seconds|PXAT unix-time-milliseconds|KEEPTTL]
		// numkeys is parsed as 64 bits so that the output doesn't depend on
		// the platform's int size.
		numkeys64, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || numkeys64 <= 0 || numkeys64 > int64((len(args)-1)/2) {
			// numkeys is invalid or doesn't match the arguments:
			// fail closed by obfuscating everything after numkeys.
			if len(args) > 1 {
				args[1] = "?"
				args = args[:2]
			}
			break
		}
		end := 1 + 2*int(numkeys64)
		obfuscateRedisArgsStep(args[:end], 1, 2)
		if end < len(args) && skipRedisExpireFlags(args, end, redisMsetexConditions) < len(args) {
			// Unknown arguments after the pairs, likely because numkeys is wrong:
			// fail closed by obfuscating everything after the pairs.
			args[end] = "?"
			args = args[:end+1]
		}

	case "MSET", "MSETNX":
		// Every 2nd argument starting from command.
		// • MSET key value [key value ...]
		// • MSETNX key value [key value ...]
		obfuscateRedisArgsStep(args, 0, 2)

	case "COMMAND":
		// Obfuscate the command whose keys are extracted as if it had been sent
		// on its own, so that its keys are kept and its values are obfuscated.
		// • COMMAND GETKEYS command [arg [arg ...]]
		// • COMMAND GETKEYSANDFLAGS command [arg [arg ...]]
		switch strings.ToUpper(args[0]) {
		case "GETKEYS", "GETKEYSANDFLAGS":
			if len(args) < 3 {
				break
			}
			if strings.ToUpper(args[1]) == "COMMAND" {
				// COMMAND has no keys, so Redis rejects this. Obfuscate
				// everything rather than recurse, which also limits the
				// recursion to a single level.
				args[2] = "?"
				args = args[:3]
				break
			}
			out.WriteString(args[0])
			out.WriteByte(' ')
			obfuscateRedisCmd(out, args[1], args[2:]...)
			return
		}

	case "CONFIG":
		// Obfuscate every value of the SET sub-command.
		// • CONFIG SET parameter value [parameter value ...]
		if strings.ToUpper(args[0]) == "SET" {
			obfuscateRedisArgsStep(args, 1, 2)
		}

	case "SENTINEL":
		// Obfuscate every value of the SET and CONFIG SET sub-commands.
		// • SENTINEL SET master-name option value [option value ...]
		// • SENTINEL CONFIG SET parameter value [parameter value ...]
		// SENTINEL DEBUG [parameter value ...] is kept on purpose: Redis only
		// accepts a fixed set of timer parameters with positive integer values
		// (milliseconds), so there's nothing sensitive to hide.
		switch strings.ToUpper(args[0]) {
		case "SET":
			obfuscateRedisArgsStep(args, 2, 2)
		case "CONFIG":
			if len(args) > 1 && strings.ToUpper(args[1]) == "SET" {
				obfuscateRedisArgsStep(args, 2, 2)
			}
		}

	case "BITFIELD":
		// Obfuscate 3rd argument to every SET sub-command:
		// • BITFIELD key [GET type offset] [SET type offset value] [INCRBY type offset increment] [OVERFLOW WRAP|SAT|FAIL]
		var n int
		for i, arg := range args {
			if n > 0 && i-n == 3 {
				args[i] = "?"
				n = 0
				// no continue: arg still holds the original token, so a masked
				// "SET" value is still recognized as the next SET sub-command.
			}
			if strings.ToUpper(arg) == "SET" {
				n = i
			}
		}

	case "SSCAN", "ZSCAN":
		// Obfuscate the MATCH pattern, which is matched against member values.
		// • SSCAN key cursor [MATCH pattern] [COUNT count]
		// • ZSCAN key cursor [MATCH pattern] [COUNT count]
		// COUNT isn't skipped, so that a malformed COUNT without a value can't
		// hide a following MATCH pattern.
		for i := 2; i < len(args); i++ {
			if strings.ToUpper(args[i]) == "MATCH" {
				obfuscateRedisArgN(args, i+1)
				i++
			}
		}

	case "ZRANGEBYLEX", "ZREVRANGEBYLEX", "ZLEXCOUNT", "ZREMRANGEBYLEX":
		// Obfuscate the lexicographical range, made of member values.
		// • ZRANGEBYLEX key min max [LIMIT offset count]
		// • ZREVRANGEBYLEX key max min [LIMIT offset count]
		// • ZLEXCOUNT key min max
		// • ZREMRANGEBYLEX key min max
		obfuscateRedisArgN(args, 1)
		obfuscateRedisArgN(args, 2)

	case "ZRANGE", "ZRANGESTORE":
		// Obfuscate the range when it is lexicographical.
		// • ZRANGE key start stop [BYSCORE|BYLEX] [REV] [LIMIT offset count] [WITHSCORES]
		// • ZRANGESTORE dst src min max [BYSCORE|BYLEX] [REV] [LIMIT offset count]
		start := 1 // skip key
		if strings.ToUpper(cmd) == "ZRANGESTORE" {
			start = 2 // skip dst and src
		}
		for i := start + 2; i < len(args); i++ {
			if strings.ToUpper(args[i]) == "BYLEX" {
				obfuscateRedisArgN(args, start)
				obfuscateRedisArgN(args, start+1)
				break
			}
		}

	case "ZADD":
		// Obfuscate every 2nd argument after potential optional ones.
		// • ZADD key [NX|XX] [GT|LT] [CH] [INCR] score member [score member ...]
		var i int
	loop:
		for i = range args {
			if i == 0 {
				continue // key
			}
			switch strings.ToUpper(args[i]) {
			case "NX", "XX", "GT", "LT", "CH", "INCR":
				// continue
			default:
				break loop
			}
		}
		obfuscateRedisArgsStep(args, i, 2)

	default:
		// Obfuscate nothing.
	}
	out.WriteString(strings.Join(args, " "))
}

// RemoveAllRedisArgs will take in a command and obfuscate all arguments following
// the command, regardless of if the command is valid Redis or not
func (*Obfuscator) RemoveAllRedisArgs(rediscmd string) string {
	fullCmd := strings.Fields(rediscmd)
	if len(fullCmd) == 0 {
		return ""
	}
	cmd, args := fullCmd[0], fullCmd[1:]

	var out strings.Builder
	out.WriteString(cmd)
	if len(args) == 0 {
		return out.String()
	}

	out.WriteByte(' ')
	switch strings.ToUpper(cmd) {
	case "BITFIELD":
		out.WriteString("?")
		for _, a := range args {
			arg := strings.ToUpper(a)
			if arg == "SET" || arg == "GET" || arg == "INCRBY" {
				out.WriteString(strings.Join([]string{"", a, "?"}, " "))
			}
		}
	case "CONFIG":
		arg := strings.ToUpper(args[0])
		if arg == "GET" || arg == "SET" || arg == "RESETSTAT" || arg == "REWRITE" {
			out.WriteString(strings.Join([]string{args[0], "?"}, " "))
		} else {
			out.WriteString("?")
		}
	default:
		out.WriteString("?")
	}

	return out.String()
}

// obfuscateRedisCompareValues obfuscates the value or digest following every
// IFEQ, IFNE, IFDEQ and IFDNE condition, starting at start. Digests are
// obfuscated too, since the XXH3 digest of a guessable value reveals it.
func obfuscateRedisCompareValues(args []string, start int) {
	for i := start; i < len(args)-1; i++ {
		switch strings.ToUpper(args[i]) {
		case "IFEQ", "IFNE", "IFDEQ", "IFDNE":
			// skip the value, so that a value spelled like a condition isn't taken for one
			i++
			args[i] = "?"
		}
	}
}

// Condition flags accepted by MSETEX, and by HSETEX in Redis (FNX, FXX) and
// Valkey (NX, XX, FNX, FXX).
var (
	redisMsetexConditions = []string{"NX", "XX"}
	redisHsetexConditions = []string{"NX", "XX", "FNX", "FXX"}
)

// skipRedisExpireFlags returns the index of the first argument at or after i
// that is neither one of the given condition flags nor an expiration flag.
//
// An expiration flag only counts as one when its argument is an integer, as
// Redis requires: otherwise the flag is returned as an unknown argument, so a
// field or value that happens to be named EX can't keep the value after it.
func skipRedisExpireFlags(args []string, i int, conditions []string) int {
	for i < len(args) {
		arg := strings.ToUpper(args[i])
		switch arg {
		case "KEEPTTL":
			i++
		case "EX", "PX", "EXAT", "PXAT":
			if i+1 < len(args) {
				if _, err := strconv.ParseInt(args[i+1], 10, 64); err != nil {
					return i
				}
			}
			i += 2 // seconds|milliseconds|unix-time
		default:
			if !slices.Contains(conditions, arg) {
				return i
			}
			i++
		}
	}
	return len(args)
}

func obfuscateRedisArgN(args []string, n int) {
	if len(args) > n {
		args[n] = "?"
	}
}

func obfuscateRedisArgsStep(args []string, start, step int) {
	if start+step-1 >= len(args) {
		// can't reach target
		return
	}
	for i := start + step - 1; i < len(args); i += step {
		args[i] = "?"
	}
}
