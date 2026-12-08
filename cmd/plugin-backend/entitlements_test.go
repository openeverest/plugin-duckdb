package main

import (
	"reflect"
	"testing"
)

func TestIdentityFromTokenUsesUsernameAndGroups(t *testing.T) {
	identity, err := identityFromToken(testUserJWT)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"alice:login", "alice", "analysts"}
	if !reflect.DeepEqual(identity.Candidates, want) {
		t.Fatalf("candidates = %#v, want %#v", identity.Candidates, want)
	}
}

func TestRoleAllowsIncludesImpliedRoles(t *testing.T) {
	if roleAllows([]string{roleRead}, roleReadWrite) {
		t.Fatal("read grant allowed writes")
	}
	if !roleAllows([]string{roleReadWrite}, roleRead) {
		t.Fatal("readWrite grant did not include read")
	}
	if !roleAllows([]string{roleAdmin}, roleReadWrite) {
		t.Fatal("admin grant did not include readWrite")
	}
}
