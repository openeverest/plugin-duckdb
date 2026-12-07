package jobkey

import (
	"strings"
	"testing"
)

func TestOperationUsesStableRunIdentityAndBoundedQueryID(t *testing.T) {
	key, id := Operation("events-import", "cron-1700000000")
	if key != "events-import-cron-1700000000" || id != key {
		t.Fatalf("key = %q, id = %q", key, id)
	}
	_, long := Operation(strings.Repeat("a", 63), strings.Repeat("b", 63))
	if len(long) > maxQueryID || long == "" {
		t.Fatalf("long query id = %q", long)
	}
	_, again := Operation(strings.Repeat("a", 63), strings.Repeat("b", 63))
	if again != long {
		t.Fatalf("query id changed: %q != %q", long, again)
	}
}
