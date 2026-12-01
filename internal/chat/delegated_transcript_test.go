package chat

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestDelegatedTranscriptOrdersBatchesAndFollowsSessionLifetime(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	history, err := NewHistoryManager()
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "saved-delegated"
	if err := history.SaveFullState(&SessionState{ID: sessionID}); err != nil {
		t.Fatal(err)
	}
	frame := func(agent, id string) json.RawMessage {
		t.Helper()
		data, err := json.Marshal(map[string]string{
			"session_id": sessionID, "agent_id": agent, "type": "assistant", "uuid": id,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	save := func(batch ...json.RawMessage) {
		t.Helper()
		lease, err := AcquireSessionWriterLease(sessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		if err := AppendDelegatedTranscript(lease, batch); err != nil {
			t.Fatal(err)
		}
	}
	save(frame("first", "first-one"), frame("second", "second-one"))
	save(frame("first", "first-two"), frame("first", "first-three"))
	read := func(agent string, offset, limit int) []string {
		t.Helper()
		var ids []string
		err := WalkDelegatedTranscript(sessionID, agent, offset, limit, func(message json.RawMessage) error {
			var header delegatedFrameHeader
			if err := json.Unmarshal(message, &header); err != nil {
				return err
			}
			ids = append(ids, header.UUID)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if actual := read("", 0, 0); !reflect.DeepEqual(actual, []string{"first-one", "second-one", "first-two", "first-three"}) {
		t.Fatalf("batch order changed: %v", actual)
	}
	if actual := read("first", 1, 1); !reflect.DeepEqual(actual, []string{"first-two"}) {
		t.Fatalf("wrong filtered page across batches: %v", actual)
	}
	if err := AppendDelegatedTranscript(nil, []json.RawMessage{frame("first", "unowned")}); err == nil {
		t.Fatal("delegated transcript accepted an unowned write")
	}
	if err := history.DeleteSession(sessionID); err != nil {
		t.Fatal(err)
	}
	if actual := read("", 0, 0); len(actual) != 0 {
		t.Fatalf("deleting the session left its child transcript: %v", actual)
	}
}
