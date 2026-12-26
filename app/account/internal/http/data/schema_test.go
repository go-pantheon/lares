package data

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/xid"
)

func TestAccountSchemaPolicy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		flag                        string
		exists, empty, create, fail bool
	}{
		{"1", false, true, true, false},
		{"1", false, false, false, true},
		{"1", true, false, false, false},
		{"", true, false, false, false},
		{"", false, true, false, true},
		{"true", false, true, false, true},
		{" 1", false, true, false, true},
	} {
		create, err := accountInitPolicy(tc.flag, tc.exists, tc.empty)
		if create != tc.create || (err != nil) != tc.fail {
			t.Errorf("unexpected initialization decision for %+v", tc)
		}
	}

	if _, err := accountZone(256); err == nil {
		t.Fatal("truncated zone")
	}

	if z, err := accountZone(255); err != nil || z != 255 {
		t.Fatal("rejected last zone")
	}
}

func TestAccountSequence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		high, last    int64
		called, valid bool
	}{
		{0, 1001, false, true},
		{1000, 1001, false, true},
		{1001, 1001, false, false},
		{1001, 1001, true, true},
		{1002, 1001, true, false},
		{0, 1000, false, false},
		{1001, xid.MaxGameID, false, true},
		{1001, xid.MaxGameID, true, false},
	} {
		if validAccountSequence(tc.high, tc.last, tc.called) != tc.valid {
			t.Errorf("unexpected sequence decision for %+v", tc)
		}
	}
}

func TestAccountDDL(t *testing.T) {
	t.Parallel()

	ddl := accountDDL(255)
	if strings.Contains(ddl, "INSERT") || strings.Contains(ddl, "IF NOT EXISTS") ||
		!strings.Contains(ddl, fmt.Sprintf("START WITH 1001 MAXVALUE %d NO CYCLE", xid.MaxGameID)) ||
		!strings.Contains(ddl, "CHECK (zone = 255)") {
		t.Fatal("unsafe bootstrap or invalid primary key range")
	}

	for _, name := range []string{"username", "apple", "google", "facebook"} {
		if !strings.Contains(ddl, name+" text NOT NULL DEFAULT ''") ||
			!strings.Contains(ddl, "CREATE UNIQUE INDEX accounts_"+name+"_uidx ON public.accounts ("+name+") WHERE "+name+" <> ''") {
			t.Errorf("missing optional identity constraint for %s", name)
		}
	}
}
