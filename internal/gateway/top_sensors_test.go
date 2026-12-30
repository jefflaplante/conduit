package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"conduit/internal/entities"
	"conduit/internal/top"
	"conduit/internal/topui"
)

func TestTopSensors(t *testing.T) {
	eh := newEntityHarness(t, false)
	reg := eh.h.reg
	now, watched, reads := time.Unix(1000, 0), false, 0
	snap := top.Snapshot{LLM: top.LLM{TokensPerSecond: 41.84}, Turns: []top.Turn{{State: top.StateWriting}, {State: top.StateQueued}}}
	s := &topSensors{reg: reg, now: func() time.Time { return now }, watched: func() bool { return watched },
		read: func() top.Snapshot { reads++; return snap }}
	if err := reg.Register(s, 0); err != nil {
		t.Fatal(err)
	}
	get := func(id string) entities.Entity {
		t.Helper()
		e, ok := reg.Get(topui.SensorPrefix + id)
		if !ok {
			t.Fatalf("no sensor %s", id)
		}
		return e
	}
	s.tick()
	if e := get(topui.SensorSpeed); e.State != "41.8" || !e.Available || e.Controllable || e.Attributes["unit"] != "tok/s" {
		t.Errorf("speed = %+v", e)
	}
	if r, w := get(topui.SensorRunning).State, get(topui.SensorWaiting).State; r != "1" || w != "1" {
		t.Errorf("running %s, waiting %s", r, w)
	}
	// Not known here is unavailable, not nought.
	if get(topui.SensorCPU).Available || get(topui.SensorMemory).Available {
		t.Error("unknown figures are shown as known")
	}

	snap.LLM.TokensPerSecond = 57
	now = now.Add(topSensorEvery)
	s.tick()
	if reads != 1 || get(topui.SensorSpeed).State != "41.8" {
		t.Errorf("read %d times with nobody looking", reads)
	}
	watched = true
	s.tick()
	if get(topui.SensorSpeed).State != "57.0" {
		t.Error("not kept current for a client that looks")
	}
	watched, now = false, now.Add(topSensorIdle)
	s.tick()
	if reads != 3 {
		t.Errorf("reads = %d, want the idle one", reads)
	}

	var ee *entities.Error
	if err := s.Execute(context.Background(), get(topui.SensorSpeed), entities.Command{}); !errors.As(err, &ee) || ee.Code != entities.CodeNotControllable {
		t.Errorf("a command got %v", err)
	}
}
