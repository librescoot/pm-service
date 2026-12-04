package inhibitor

import (
	"io"
	"log"
	"testing"

	"github.com/alicebob/miniredis/v2"
	redis_ipc "github.com/librescoot/redis-ipc"
)

// Owners rewrite one entry to change their hold; the mirror must follow the
// new type, not keep the classification of the first write.
func TestRedisSyncFollowsRewrittenEntry(t *testing.T) {
	mr := miniredis.RunT(t)
	client, err := redis_ipc.New(redis_ipc.WithURL(mr.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	logger := log.New(io.Discard, "", 0)
	changes := 0
	m := &Manager{logger: logger, onChange: func() { changes++ }}

	write := func(kind string) {
		t.Helper()
		if err := client.HSet(redisInhibitHash, "alarm-active", `{"who":"librescoot-alarm","why":"held","type":"`+kind+`"}`); err != nil {
			t.Fatal(err)
		}
		m.syncRedisInhibitors(client, logger)
	}

	write("block")
	if !m.HasBlockingInhibitors("hibernate", true) || changes != 1 {
		t.Fatalf("block entry not mirrored (changes=%d)", changes)
	}
	write("block-except-last-ditch")
	if m.HasBlockingInhibitors("hibernate", true) || !m.HasBlockingInhibitors("hibernate", false) || changes != 2 {
		t.Fatalf("rewritten type not mirrored (changes=%d)", changes)
	}
	write("block-except-last-ditch")
	if changes != 2 || len(m.GetInhibitors()) != 1 {
		t.Fatalf("unchanged entry reported as change (changes=%d, entries=%d)", changes, len(m.GetInhibitors()))
	}
	if _, err := client.Do("HDEL", redisInhibitHash, "alarm-active"); err != nil {
		t.Fatal(err)
	}
	m.syncRedisInhibitors(client, logger)
	if len(m.GetInhibitors()) != 0 || changes != 3 {
		t.Fatalf("removed entry still mirrored (changes=%d)", changes)
	}
}
