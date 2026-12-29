// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"testing"
)

func TestPatternNextSegment(t *testing.T) {
	star, segment, _ := nextSegment("*test123")
	if !star || segment != "test123" {
		t.Errorf("expected segment not found: %v, %v", star, segment)
	}

	star, segment, _ = nextSegment("test123*")
	if star || segment != "test123" {
		t.Errorf("expected segment not found: %v, %v", star, segment)
	}

	star, segment, _ = nextSegment("*test123*")
	if !star || segment != "test123" {
		t.Errorf("expected segment not found: %v, %v", star, segment)
	}

	star, segment, _ = nextSegment("*test*123*")
	if !star || segment != "test" {
		t.Errorf("expected segment not found: %v, %v", star, segment)
	}

	star, segment, _ = nextSegment("test")
	if star || segment != "test" {
		t.Errorf("expected segment not found: %v, %v", star, segment)
	}

	star, segment, _ = nextSegment("**")
	if !star || segment != "" {
		t.Errorf("expected segment not found: %v, %v", star, segment)
	}
}

func TestPatternMatches(t *testing.T) {
	t.Run("sensitive-case", func(t *testing.T) {
		if !PatternMatches("*abc*", "/abc/", false) {
			t.Error("should match")
		}

		if !PatternMatches("*test123", "aaatest123", false) {
			t.Error("should match")
		}

		if PatternMatches("*test456", "aaatest123", false) {
			t.Error("shouldn't match")
		}

		if !PatternMatches("*", "test123", false) {
			t.Error("should match")
		}

		if !PatternMatches("test*", "test123", false) {
			t.Error("should match")
		}

		if !PatternMatches("t*123", "test123", false) {
			t.Error("should match")
		}

		if !PatternMatches("t*1*3", "test123", false) {
			t.Error("should match")
		}

		if !PatternMatches("*t*1*3", "atest123", false) {
			t.Error("should match")
		}

		if PatternMatches("*t*9*3", "atest123", false) {
			t.Error("shouldn't match")
		}

		if PatternMatches("*.c", "test.ct", false) {
			t.Error("shouldn't match")
		}
	})

	t.Run("repeated-suffix", func(t *testing.T) {
		if !PatternMatches("*.so", "evil.so.so", false) {
			t.Error("should match")
		}

		if !PatternMatches("*passwd", "passwdpasswd", false) {
			t.Error("should match")
		}

		if !PatternMatches("*aa", "aaa", false) {
			t.Error("should match")
		}

		if !PatternMatches("passwd*passwd", "passwdpasswd", false) {
			t.Error("should match")
		}

		// controls: the suffix must genuinely be at the end
		if !PatternMatches("*.so", "lib.so", false) {
			t.Error("should match")
		}

		if PatternMatches("*.so", "evil.so.soX", false) {
			t.Error("shouldn't match")
		}

		if PatternMatches("passwd*passwd", "passwd", false) {
			t.Error("shouldn't match")
		}
	})

	t.Run("insensitive-case", func(t *testing.T) {
		if !PatternMatches("*TEST123", "aaatest123", true) {
			t.Error("should match")
		}

		if PatternMatches("*TEST456", "aaatest123", true) {
			t.Error("shouldn't match")
		}

		if !PatternMatches("test*", "TEST123", true) {
			t.Error("should match")
		}

		if !PatternMatches("T*123", "test123", true) {
			t.Error("should match")
		}

		if !PatternMatches("T*t123", "tEsT123", true) {
			t.Error("should match")
		}
	})

	t.Run("insensitive-unicode-fold", func(t *testing.T) {
		const kelvin = "\u212a" // folds to "k"
		const longS = "\u017f"  // folds to "s"

		if !PatternMatches("k", kelvin, true) {
			t.Error("should match")
		}

		if !PatternMatches("ks", kelvin+longS, true) {
			t.Error("should match")
		}

		if !PatternMatches("k*.exe", kelvin+"foo.exe", true) {
			t.Error("should match")
		}

		if !PatternMatches("*k*.exe", "x"+kelvin+"y.exe", true) {
			t.Error("should match")
		}

		if !PatternMatches("*s*.dll", "x"+longS+"y.dll", true) {
			t.Error("should match")
		}

		if !PatternMatches("*k*s*", "a"+kelvin+"b"+longS+"c", true) {
			t.Error("should match")
		}

		if PatternMatches("*z*.exe", "x"+kelvin+"y.exe", true) {
			t.Error("shouldn't match")
		}
	})

	t.Run("insensitive-str-shorter-than-prefix", func(t *testing.T) {
		const winlogon = `HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon`
		const parent = `HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft`
		const kelvin = "K" // folds to "k"

		for _, tc := range []struct{ pattern, str string }{
			{winlogon, parent},
			{winlogon + `*`, parent},
			{winlogon + `\*`, parent},
			{"abcd", "ab"},
			{"ABCD", "ab"},
			{"abcd*", "ab"},
			{"abc*d", "ab"},
			{"a" + kelvin, "a"},
		} {
			if PatternMatches(tc.pattern, tc.str, true) {
				t.Errorf("%q shouldn't match %q", tc.pattern, tc.str)
			}
			if PatternMatches(tc.pattern, tc.str, false) {
				t.Errorf("%q shouldn't match %q (case sensitive)", tc.pattern, tc.str)
			}
		}

		if !PatternMatches(winlogon, `hkey_local_machine\software\microsoft\windows nt\currentversion\winlogon`, true) {
			t.Error("should match")
		}
	})
}

func BenchmarkNextSegment(b *testing.B) {
	for i := 0; i < b.N; i++ {
		star, segment, _ := nextSegment("*test*123*")
		if !star || segment != "test" {
			b.Fatalf("expected segment not found: %v, %v", star, segment)
		}
	}
}
