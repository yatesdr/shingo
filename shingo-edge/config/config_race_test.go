package config

import (
	"sync"
	"testing"
)

// TestRace_AdoptLeavesUnchangedFieldsAlone: Adopt writes only the leaves the
// save changed, so a goroutine reading an unchanged field without the lock is
// not raced, even by a save that writes the same value. The live readers take
// the lock through an accessor (Config.AutoConfirm, WarLinkSettings,
// StationID); this holds the rule beneath them. Meaningful under -race (go
// test -race -run TestRace_ ./config/).
func TestRace_AdoptLeavesUnchangedFieldsAlone(t *testing.T) {
	live := Defaults()
	live.Messaging.Kafka.Brokers = []string{"b1:9092"}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Lock-free reads of fields the save below does not change.
			_ = live.Web.AutoConfirm
			_ = live.WarLink.Host
			_ = live.StationUID
			_ = len(live.Messaging.Kafka.Brokers)
		}
	}()
	for i := 0; i < 50; i++ {
		draft := live.Clone()
		draft.SimCoreAPI = "http://core.test/" + string(rune('a'+i%26))
		live.Adopt(draft)
	}
	close(stop)
	wg.Wait()
	live.RLock()
	defer live.RUnlock()
	if live.SimCoreAPI == "" || live.WarLink.Host != "localhost" || len(live.Messaging.Kafka.Brokers) != 1 {
		t.Errorf("after adopt: core=%q host=%q brokers=%v", live.SimCoreAPI, live.WarLink.Host, live.Messaging.Kafka.Brokers)
	}
}
