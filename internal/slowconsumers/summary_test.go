package slowconsumers

import (
	"testing"
	"time"
)

func TestSummarizeGroupsByConsumer(t *testing.T) {
	now := time.Now()
	evs := []Event{
		{Time: now, Kind: "client", ClientName: "media-indexer", Pending: 3355443},
		{Time: now, Kind: "client", ClientName: "media-indexer", Pending: 1024},
		{Time: now, Kind: "client", ConnName: "adhoc-tool", Pending: 100},
		{Time: now, Kind: "leafnode", IP: "192.0.2.7"},
	}
	want := "media-indexer (client), 2 slow-consumer disconnects, pending 3.2 MiB; adhoc-tool (client), 1 slow-consumer disconnect, pending 100 B; " +
		"connection from 192.0.2.7 (leafnode), 1 slow-consumer disconnect"
	if got := Summarize(evs, 5); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got := Summarize(evs, 1); got != "media-indexer (client), 2 slow-consumer disconnects, pending 3.2 MiB; 2 more" {
		t.Errorf("capped: %q", got)
	}
}

func TestFormatBytes(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 3355443: "3.2 MiB", 5 << 30: "5.0 GiB"} {
		if got := FormatBytes(in); got != want {
			t.Errorf("%d: %q want %q", in, got, want)
		}
	}
}

func TestSubjectsSkipsInboxesAndDuplicates(t *testing.T) {
	got := subjects([]string{"_INBOX.abc.*", "evt.a.>", "evt.a.>", "evt.b"})
	if len(got) != 2 || got[0] != "evt.a.>" || got[1] != "evt.b" {
		t.Errorf("%v", got)
	}
}
