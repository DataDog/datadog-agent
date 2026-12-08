// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package wineventlog

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateFilterXmlAccepted(t *testing.T) {
	cases := []struct {
		name string
		xml  string
	}{
		{"single Select", `<QueryList><Query Id="0" Path="System"><Select Path="System">*</Select></Query></QueryList>`},
		{"multiple Queries", `<QueryList>
			<Query Id="0" Path="System"><Select Path="System">*</Select></Query>
			<Query Id="1" Path="Application"><Select Path="Application">*</Select></Query>
		</QueryList>`},
		{"Select + Suppress", `<QueryList><Query Id="0">
			<Select Path="Application">*[System[EventID=1033]]</Select>
			<Suppress Path="Application">*[EventData/Data[4]='0']</Suppress>
		</Query></QueryList>`},
		{"XML declaration allowed", `<?xml version="1.0" encoding="utf-8"?><QueryList><Query Id="0"><Select Path="System">*</Select></Query></QueryList>`},
		{"comments and whitespace", `<QueryList>
			<!-- a comment -->
			<Query Id="0"><Select Path="System">*</Select></Query>
		</QueryList>`},
		{"CDATA in XPath body", `<QueryList><Query Id="0"><Select Path="System"><![CDATA[*[System[Provider[@Name='X']]]]]></Select></Query></QueryList>`},
		{"channel name with slash and spaces", `<QueryList><Query Id="0" Path="Microsoft-Windows-Sysmon/Operational"><Select Path="Windows PowerShell">*</Select></Query></QueryList>`},
		{"entity-escaped XPath body", `<QueryList><Query Id="0"><Select Path="System">*[System[Provider[@Name=&apos;EventLog&apos;]]]</Select></Query></QueryList>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, ValidateFilterXml(tc.xml))
		})
	}
}

func TestValidateFilterXmlRejected(t *testing.T) {
	cases := []struct {
		name   string
		xml    string
		reason string
	}{
		{"empty string", "", "missing <QueryList> root"},
		{"whitespace only", "   \n", "missing <QueryList> root"},
		{"wrong root element", `<Foo/>`, "expected <QueryList> root"},
		{"disallowed child of QueryList", `<QueryList><Foo/></QueryList>`, "<QueryList> may only contain <Query>"},
		{"disallowed child of Query", `<QueryList><Query><Foo/></Query></QueryList>`, "<Query> may only contain <Select> or <Suppress>"},
		{"nested element inside Select", `<QueryList><Query><Select Path="X"><Nested/></Select></Query></QueryList>`, "is not allowed inside <Select>"},
		{"nested element inside Suppress", `<QueryList><Query><Suppress Path="X"><Nested/></Suppress></Query></QueryList>`, "is not allowed inside <Suppress>"},
		{"two root elements",
			`<QueryList><Query><Select Path="X">*</Select></Query></QueryList>` +
				`<QueryList><Query><Select Path="X">*</Select></Query></QueryList>`,
			"only one <QueryList> root"},
		{"unclosed element", `<QueryList><Query>`, "malformed XML"},
		{"unbalanced tags", `<QueryList></Query></QueryList>`, "malformed XML"},
		{"junk before root", `hello<QueryList/>`, "text outside root"},
		{"junk after root",
			`<QueryList><Query><Select Path="X">*</Select></Query></QueryList>trailing`,
			"text outside root"},
		{"not XML", `not even xml`, "text outside root"},
		{"empty QueryList self-closing", `<QueryList/>`, "<QueryList> must contain at least one <Query>"},
		{"empty QueryList long form", `<QueryList></QueryList>`, "<QueryList> must contain at least one <Query>"},
		{"empty Query", `<QueryList><Query Id="0"/></QueryList>`, "<Query> must contain at least one <Select> or <Suppress>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateFilterXml(tc.xml)
			require.Error(t, err, "expected rejection for %q", tc.xml)
			assert.Contains(t, err.Error(), tc.reason,
				"expected reason %q in %q", tc.reason, err.Error())
		})
	}
}

// TestStructuredQueryIsPinnedToChannels prevents user-controlled QueryList
// Path attributes from becoming unsandboxed file paths. A live Windows test
// also checks the Event Log service's response to an actual .evtx path.
func TestStructuredQueryIsPinnedToChannels(t *testing.T) {
	contents, err := os.ReadFile("wineventlog_windows.go")
	require.NoError(t, err)
	foundStructuredBranch, channelFlag, fileFlag := structuredQueryFlags(t, contents)
	require.True(t, foundStructuredBranch, "Run must branch on q.IsStructured")
	require.True(t, channelFlag, "structured queries must pass EvtQueryChannelPath")
	require.False(t, fileFlag, "structured queries must not pass EvtQueryFilePath")

	// Negative control: swapping the path kind must fail this guard even if
	// the Event Log service is not available on this machine.
	bad := strings.Replace(string(contents), "flags |= evtQueryChannelPath", "flags |= evtQueryFilePath", 1)
	require.NotEqual(t, string(contents), bad)
	_, badChannel, badFile := structuredQueryFlags(t, []byte(bad))
	require.False(t, badChannel, "negative control still permits channel path")
	require.True(t, badFile, "negative control did not select file path")
}

func structuredQueryFlags(t *testing.T, contents []byte) (foundStructuredBranch, channelFlag, fileFlag bool) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "wineventlog_windows.go", contents, 0)
	require.NoError(t, err)
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Run" {
			return true
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			branch, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			cond, ok := branch.Cond.(*ast.SelectorExpr)
			if !ok || cond.Sel.Name != "IsStructured" {
				return true
			}
			q, ok := cond.X.(*ast.Ident)
			if !ok || q.Name != "q" {
				return true
			}
			foundStructuredBranch = true
			for _, stmt := range branch.Body.List {
				assignment, ok := stmt.(*ast.AssignStmt)
				if !ok || assignment.Tok != token.OR_ASSIGN || len(assignment.Lhs) != 1 || len(assignment.Rhs) != 1 {
					continue
				}
				lhs, ok := assignment.Lhs[0].(*ast.Ident)
				if !ok || lhs.Name != "flags" {
					continue
				}
				rhs, ok := assignment.Rhs[0].(*ast.Ident)
				if ok && rhs.Name == "evtQueryChannelPath" {
					channelFlag = true
				}
				if ok && rhs.Name == "evtQueryFilePath" {
					fileFlag = true
				}
			}
			return false
		})
		return false
	})
	return foundStructuredBranch, channelFlag, fileFlag
}

// TestValidateFilterXmlDeepNestingRejected proves the schema cap holds
// even for pathological inputs that try to exceed the three-level depth.
func TestValidateFilterXmlDeepNestingRejected(t *testing.T) {
	// Inside <Select>, any nested element is rejected — however deep.
	const open = `<QueryList><Query Id="0"><Select Path="System">`
	const close = `</Select></Query></QueryList>`
	deep := open + strings.Repeat("<x>", 1000) + strings.Repeat("</x>", 1000) + close
	err := ValidateFilterXml(deep)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not allowed inside <Select>")
}

// TestValidateFilterXmlLargeAllowedInput ensures a large but schema-valid
// query (many Queries at depth 2) is accepted in reasonable time.
func TestValidateFilterXmlLargeAllowedInput(t *testing.T) {
	var b strings.Builder
	b.WriteString("<QueryList>")
	for i := 0; i < 1000; i++ {
		b.WriteString(`<Query Id="`)
		b.WriteString("x")
		b.WriteString(`"><Select Path="System">*</Select></Query>`)
	}
	b.WriteString("</QueryList>")
	require.NoError(t, ValidateFilterXml(b.String()))
}

func filterXmlWithPath(p string) string {
	return `<QueryList><Query Id="0"><Select Path="` + p + `">*</Select></Query></QueryList>`
}

// Non-file:// Path values are channels and are left to the Event Log service,
// which rejects file-like names as invalid channels (see the Windows test).
func TestFilterXmlNonFileValuesAreChannels(t *testing.T) {
	for _, p := range []string{"System", "Microsoft-Windows-Sysmon/Operational", `C:\x.evtx`, `\\server\share\x.evtx`, "file:/C:\\x.evtx", "file:C:\\x.evtx", " file://C:\\x.evtx"} {
		files, err := FilterXmlFiles(filterXmlWithPath(p))
		require.NoError(t, err, "Path %q", p)
		assert.Empty(t, files, "Path %q must be treated as a channel", p)
	}
}

func TestFilterXmlFilesAcceptsCanonicalPaths(t *testing.T) {
	cases := []struct{ xml, want string }{
		{filterXmlWithPath(`file://C:\logs\app.evtx`), `C:\logs\app.evtx`},
		{filterXmlWithPath(`FILE://c:\logs\app.evtx`), `c:\logs\app.evtx`},
		{filterXmlWithPath(`File://C:\Program Files\x y\app.evtx`), `C:\Program Files\x y\app.evtx`},
		{filterXmlWithPath(`file://C:\PROGRA~1\app.evtx`), `C:\PROGRA~1\app.evtx`},
		{filterXmlWithPath(`file&#58;//C:\logs\app.evtx`), `C:\logs\app.evtx`},
		{`<QueryList><Query Id="0" Path="file://C:\a.evtx"><Select Path="file://C:\a.evtx">*</Select><Suppress Path="file://C:\b.evtx">*</Suppress></Query></QueryList>`, `C:\a.evtx|C:\b.evtx`},
		{`<QueryList><Query Id="0"><Select path="file://C:\lower.evtx">*</Select></Query></QueryList>`, `C:\lower.evtx`},
		{`<QueryList xmlns:x="urn:x"><Query Id="0"><Select x:Path="file://C:\ns.evtx" Path="System">*</Select></Query></QueryList>`, `C:\ns.evtx`},
	}
	for _, tc := range cases {
		files, err := FilterXmlFiles(tc.xml)
		require.NoError(t, err, tc.xml)
		assert.Equal(t, tc.want, strings.Join(files, "|"), tc.xml)
	}
}

func TestFilterXmlFilesRejectsNonCanonicalPaths(t *testing.T) {
	for _, p := range []string{
		`file://`, `file://C:`, `file://C:\`, `file://x.evtx`, `file://\x.evtx`, `file://C:x.evtx`,
		`file:///C:/x.evtx`, `file://C:/x.evtx`, `file://localhost/C:/x.evtx`,
		`file://C:\a\..\x.evtx`, `file://C:\.\x.evtx`, `file://C:\a\\x.evtx`, `file://C:\a\`,
		`file://C:\x.evtx.`, `file://C:\x.evtx `, `file://C:\dir.\x.evtx`, `file://C:\dir \x.evtx`,
		`file://\\?\C:\x.evtx`, `file://\\.\C:\x.evtx`, `file://\\server\share\x.evtx`,
		`file://C:\x.evtx::$DATA`, `file://C:\x.evtx:s`,
		`file://C:\NUL`, `file://C:\a\con.evtx`, `file://C:\COM1.evtx`, `file://C:\lpt9`, `file://C:\COM¹`, `file://C:\CONOUT$`,
		`file://C:\a&#9;b.evtx`, `file://C:\a&#10;b.evtx`, `file://C:\*.evtx`, `file://C:\a?.evtx`, `file://C:\a&quot;b.evtx`,
		`file://%SystemDrive%\x.evtx`,
	} {
		_, err := FilterXmlFiles(filterXmlWithPath(p))
		require.Error(t, err, "Path %q must be rejected", p)
		assert.Contains(t, err.Error(), "canonical absolute path", "Path %q", p)
	}
}

func TestFilterXmlFilesDedupesAndCaps(t *testing.T) {
	files, err := FilterXmlFiles(`<QueryList><Query Id="0" Path="file://C:\a.evtx"><Select Path="file://C:\a.evtx">*</Select></Query></QueryList>`)
	require.NoError(t, err)
	assert.Equal(t, []string{`C:\a.evtx`}, files)

	build := func(n int) string {
		var b strings.Builder
		b.WriteString("<QueryList>")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, `<Query Id="%d"><Select Path="file://C:\l%d.evtx">*</Select></Query>`, i, i)
		}
		b.WriteString("</QueryList>")
		return b.String()
	}
	files, err = FilterXmlFiles(build(MaxFilterXmlFiles))
	require.NoError(t, err)
	assert.Len(t, files, MaxFilterXmlFiles)
	_, err = FilterXmlFiles(build(MaxFilterXmlFiles + 1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most")
}
