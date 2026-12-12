// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package wineventlog

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// ValidateFilterXML checks that xmlStr parses as a <QueryList> structured
// query conforming to the Windows Event Log schema, rejecting anything
// that could reach EvtQuery with unexpected structure. Runs before the
// string is handed to wevtapi so malformed or schema-violating input is
// caught in-process.
//
// Accepted shape (maximum three element levels):
//
//	<QueryList>
//	  <Query Id="N" Path="...">              (zero or more)
//	    <Select Path="...">XPATH</Select>    (zero or more)
//	    <Suppress Path="...">XPATH</Suppress> (zero or more)
//	  </Query>
//	</QueryList>
//
// Text content inside <Select> and <Suppress> is the XPath expression and
// is passed through verbatim — its syntax is wevtapi's concern. XML
// comments, processing instructions, and directives (outside CDATA) are
// allowed and ignored. No element may appear below <Select> or
// <Suppress>; that upper bound is what keeps this validator finite.
//
// Path attributes: a value starting with "file://" (any case) names an .evtx
// file and must be followed by a canonical absolute path (see
// canonicalEvtxPath); FilterXMLFiles returns those files so the caller can
// check them against AllowedPaths. Any other value is a channel name and is
// left to the Event Log service.
//
// Returns a nil error on success; on failure returns an error whose
// message is a short human-readable reason (no "--FilterXml:" prefix —
// callers prepend their own context).
func ValidateFilterXML(xmlStr string) error {
	_, err := FilterXMLFiles(xmlStr)
	return err
}

// FilterXMLFiles validates xmlStr like ValidateFilterXML and returns the
// distinct log files its Path attributes name (the canonical paths after
// "file://"), in first-seen order. Callers must check each one against the
// sandbox before running the query; see filePathFromAttr.
func FilterXMLFiles(xmlStr string) ([]string, error) {
	var files []string
	seen := map[string]bool{}
	dec := xml.NewDecoder(strings.NewReader(xmlStr))
	// frame tracks per-element state so we can require non-empty content
	// (a QueryList with no <Query>, or a <Query> with no <Select>/<Suppress>,
	// passes XML well-formedness but is rejected by EvtQuery with a generic
	// "specified query is invalid" / "parameter is incorrect" error — catch
	// it in-process for a clearer diagnostic).
	type frame struct {
		name     string
		sawChild bool
	}
	var stack []frame
	sawRoot := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("malformed XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			switch len(stack) {
			case 0:
				if sawRoot {
					return nil, errors.New("only one <QueryList> root is allowed")
				}
				if name != "QueryList" {
					return nil, fmt.Errorf("expected <QueryList> root element, got <%s>", name)
				}
				sawRoot = true
			case 1:
				if name != "Query" {
					return nil, fmt.Errorf("<QueryList> may only contain <Query> elements, got <%s>", name)
				}
			case 2:
				if name != "Select" && name != "Suppress" {
					return nil, fmt.Errorf("<Query> may only contain <Select> or <Suppress> elements, got <%s>", name)
				}
			default:
				return nil, fmt.Errorf("<%s> is not allowed inside <%s>", name, stack[len(stack)-1].name)
			}
			for _, a := range t.Attr {
				p, isFile, err := filePathFromAttr(name, a)
				if err != nil {
					return nil, err
				}
				if isFile && !seen[p] {
					if len(files) == MaxFilterXMLFiles {
						return nil, fmt.Errorf("at most %d distinct file:// paths are allowed", MaxFilterXMLFiles)
					}
					seen[p] = true
					files = append(files, p)
				}
			}
			if len(stack) > 0 {
				stack[len(stack)-1].sawChild = true
			}
			stack = append(stack, frame{name: name})
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, fmt.Errorf("unexpected closing tag </%s>", t.Name.Local)
			}
			top := stack[len(stack)-1]
			if (top.name == "QueryList" || top.name == "Query") && !top.sawChild {
				if top.name == "QueryList" {
					return nil, errors.New("<QueryList> must contain at least one <Query>")
				}
				return nil, errors.New("<Query> must contain at least one <Select> or <Suppress>")
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			// Text content inside elements is valid (XPath bodies in
			// Select/Suppress). Text outside any element — before the
			// root, between siblings at the top level, or after the
			// root closes — is not; reject anything but whitespace.
			if len(stack) == 0 && strings.TrimSpace(string(t)) != "" {
				return nil, errors.New("unexpected text outside root element")
			}
		}
	}
	if !sawRoot {
		return nil, errors.New("missing <QueryList> root element")
	}
	if len(stack) != 0 {
		return nil, fmt.Errorf("unclosed element <%s>", stack[len(stack)-1].name)
	}
	return files, nil
}

// MaxFilterXMLFiles caps the distinct file:// paths in one --FilterXml query;
// each is held open (pinned) for the whole query.
const MaxFilterXMLFiles = 16

// filePathFromAttr classifies one attribute of a QueryList element.
//
// A Path value names a channel unless it starts with "file://" (any case), in
// which case the Event Log service opens the rest as a backup .evtx file
// ([MS-EVEN6] 2.2.16) — even under EvtQueryChannelPath. Channel values are
// returned as not-a-file and are left to the service. For a file the rest
// must be a canonical absolute drive path (see canonicalEvtxPath), so the
// shell and the service resolve the exact same string the same way, and the
// caller can check it against AllowedPaths.
//
// Every attribute whose local name is "path" (any case, any namespace) is
// classified, so a prefix or case variant cannot carry an unchecked file.
func filePathFromAttr(elem string, a xml.Attr) (path string, isFile bool, err error) {
	if !strings.EqualFold(a.Name.Local, "Path") {
		return "", false, nil
	}
	const scheme = "file://"
	v := a.Value
	if len(v) < len(scheme) || !strings.EqualFold(v[:len(scheme)], scheme) {
		return "", false, nil
	}
	rest := v[len(scheme):]
	if reason := canonicalEvtxPath(rest); reason != "" {
		return "", false, fmt.Errorf("<%s> Path %q: file:// must be followed by a canonical absolute path like C:\\logs\\app.evtx (%s)", elem, v, reason)
	}
	return rest, true, nil
}

// canonicalEvtxPath returns "" if p is a canonical absolute drive path, or a
// short reason it is not.
//
// After "file://" the service applies full Win32 path handling (tested):
// '/' as a separator, '.' and '..' resolution, trimming of trailing dots and
// spaces, \\?\ and \\.\ device paths, UNC shares, drive-relative and relative
// paths, and ::$DATA stream suffixes. The sandbox opens names through the NT
// API and does not apply those rewrites, so any of them could make the two
// resolve different files. Accepting only a form both sides read identically
// removes that class of mismatch.
func canonicalEvtxPath(p string) string {
	if len(p) < 4 || !isASCIILetter(p[0]) || p[1] != ':' || p[2] != '\\' {
		return "must start with a drive letter, e.g. C:\\"
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c < 0x20 || c == 0x7f:
			return "control characters are not allowed"
		case c == ':' && i != 1:
			return "':' is only allowed after the drive letter (no alternate data streams)"
		case strings.IndexByte(`/<>"|?*`, c) >= 0:
			return fmt.Sprintf("character %q is not allowed", c)
		}
	}
	if filepath.Clean(p) != p {
		return "no '.', '..', repeated or trailing separators"
	}
	for _, comp := range strings.Split(p[3:], `\`) {
		if strings.HasSuffix(comp, ".") || strings.HasSuffix(comp, " ") {
			return fmt.Sprintf("component %q ends in '.' or ' ', which Windows trims", comp)
		}
		if isReservedDeviceName(comp) {
			return fmt.Sprintf("component %q is a reserved device name", comp)
		}
	}
	return ""
}

func isASCIILetter(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }

// isReservedDeviceName reports whether comp names a DOS device (CON, PRN, AUX,
// NUL, COM0-9, LPT0-9, CONIN$, CONOUT$, including superscript-digit variants),
// with or without an extension, which Win32 maps to a device.
func isReservedDeviceName(comp string) bool {
	base := comp
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " ")
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(base) >= 4 {
		pfx := strings.ToUpper(base[:3])
		if pfx == "COM" || pfx == "LPT" {
			switch base[3:] {
			case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
				return true
			}
		}
	}
	return false
}
