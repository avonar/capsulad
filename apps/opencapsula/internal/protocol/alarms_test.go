package protocol

import "testing"

func TestAlarmSnapshotWire(t *testing.T) {
	m, err := Decode([]byte(`{"type":"alarms","alarms":{"rings":[{"alarm_id":"tea","in_ms":2200,"label":"Tea","music":"bells","volume":35}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := AlarmRing{AlarmID: "tea", InMS: 2200, Label: "Tea", Music: "bells", Volume: 35}
	if m.Type != TypeAlarms || len(m.Alarms.Rings) != 1 || m.Alarms.Rings[0] != want {
		t.Fatalf("unexpected snapshot: %+v", m.Alarms)
	}
	for _, raw := range []string{
		`{"type":"alarms","alarms":{"rings":null}}`,
		`{"type":"alarms","alarms":{"rings":[]}}`,
	} {
		m, err := Decode([]byte(raw))
		if err != nil || len(m.Alarms.Rings) != 0 {
			t.Fatalf("empty snapshot %s: %v, %v", raw, m, err)
		}
	}
	m, err = Decode([]byte(`{"type":"alarms","alarms":{"rings":[{"alarm_id":"now","in_ms":0}]}}`))
	if err != nil || len(m.Alarms.Rings) != 1 || m.Alarms.Rings[0].InMS != 0 {
		t.Fatalf("explicit zero relative delay: %v, %v", m, err)
	}
}

func TestAlarmSnapshotRejectsInvalidInput(t *testing.T) {
	for _, raw := range []string{
		`{"type":"alarms"}`,
		`{"type":"alarms","alarms":null}`,
		`{"type":"alarms","alarms":{}}`,
		`{"type":"alarms","alarms":{"rings":[{"alarm_id":"id"}]}}`,
		`{"type":"alarms","alarms":{"rings":[{"alarm_id":"id","in_ms":null}]}}`,
		`{"type":"alarms","alarms":{"rings":[{"in_ms":100}]}}`,
		`{"type":"alarms","alarms":{"rings":[{"alarm_id":"id","in_ms":-120001}]}}`,
		`{"type":"alarms","alarms":{"rings":[{"alarm_id":"id","in_ms":9223372036854775807}]}}`,
		`{"type":"alarms","alarms":{"rings":[{"alarm_id":"id","in_ms":100,"volume":101}]}}`,
	} {
		if _, err := Decode([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid alarm snapshot %s", raw)
		}
	}
	m := &Message{Type: TypeAlarms, Alarms: &Alarms{Rings: make([]AlarmRing, 257)}}
	for i := range m.Alarms.Rings {
		m.Alarms.Rings[i].AlarmID = "valid"
	}
	if _, err := Encode(m); err == nil {
		t.Fatal("accepted an oversized snapshot")
	}
}
