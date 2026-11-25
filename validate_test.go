package exaroton

import (
	"context"
	"strings"
	"testing"
)

func TestValidateSpecIDs(t *testing.T) {
	valid := []string{
		testServerID,
		testPoolID,
		testSoftwareID,
	}
	for _, id := range valid {
		if err := validateServerID(id); err != nil {
			t.Fatalf("validateServerID(%q) = %v", id, err)
		}
		if err := validatePoolID(id); err != nil {
			t.Fatalf("validatePoolID(%q) = %v", id, err)
		}
		if err := validateSoftwareID(id); err != nil {
			t.Fatalf("validateSoftwareID(%q) = %v", id, err)
		}
	}

	base := testServerID[:specIDLength-1]
	invalid := []string{
		"",
		"short",
		strings.Repeat("a", specIDLength-1),
		strings.Repeat("a", specIDLength+1),
		base + "/",
		base + `\`,
		base + "?",
		base + "#",
		base + ".",
		base + "%",
		base + " ",
		base + "-",
	}
	for _, id := range invalid {
		if err := validateServerID(id); err == nil {
			t.Fatalf("validateServerID(%q) succeeded", id)
		}
		if err := validatePoolID(id); err == nil {
			t.Fatalf("validatePoolID(%q) succeeded", id)
		}
		if err := validateSoftwareID(id); err == nil {
			t.Fatalf("validateSoftwareID(%q) succeeded", id)
		}
	}
}

func TestValidatePathSegmentIDs(t *testing.T) {
	validators := map[string]func(string) error{
		"backup": validateBackupID,
		"domain": validateDomainID,
		"access": validateAccessID,
	}

	valid := []string{
		"Xy7zAb3dEf6hIj9k",
		"backup-1",
		"backup_1",
	}
	invalid := []string{
		"",
		"   ",
		".",
		"..",
		"../x",
		"a/b",
		`a\b`,
		"a?b",
		"a#b",
		"a b",
		"a\tb",
		"a.b",
	}

	for kind, validate := range validators {
		for _, id := range valid {
			if err := validate(id); err != nil {
				t.Fatalf("%s validate(%q) = %v", kind, id, err)
			}
		}
		for _, id := range invalid {
			if err := validate(id); err == nil {
				t.Fatalf("%s validate(%q) succeeded", kind, id)
			}
		}
	}
}

func TestPlayerListRefValidatesAddRemove(t *testing.T) {
	c, err := NewClient("tok", WithBaseURL("http://127.0.0.1:1/"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	var nilList *PlayerListRef
	if err := nilList.Add(ctx, "entry"); err == nil {
		t.Fatal("nil PlayerListRef.Add succeeded")
	}
	if err := nilList.Remove(ctx, "entry"); err == nil {
		t.Fatal("nil PlayerListRef.Remove succeeded")
	}

	for _, name := range []string{"", "..", "../x", "a/b", "a b"} {
		list := c.Server(testServerID).PlayerList(name)
		if err := list.Add(ctx, "entry"); err == nil {
			t.Fatalf("Add with list name %q succeeded", name)
		}
		if err := list.Remove(ctx, "entry"); err == nil {
			t.Fatalf("Remove with list name %q succeeded", name)
		}
	}
}

func TestOpenWebSocketValidatesRef(t *testing.T) {
	ctx := context.Background()

	var nilServer *ServerRef
	if _, err := nilServer.OpenWebSocket(ctx); err == nil {
		t.Fatal("nil ServerRef.OpenWebSocket succeeded")
	}

	c, err := NewClient("tok", WithBaseURL("http://127.0.0.1:1/"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "short", strings.Repeat("a", specIDLength-1)} {
		if _, err := c.Server(id).OpenWebSocket(ctx); err == nil {
			t.Fatalf("OpenWebSocket with server ID %q succeeded", id)
		}
	}
}
