package control

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"pccontroller.local/controller/internal/appconfig"
	"pccontroller.local/controller/internal/native"
)

func TestClipboardInfernalCinema(t *testing.T) {
	raw, err := os.ReadFile("testdata/infernal-cinema-effects.json")
	if err != nil {
		t.Fatal(err)
	}
	var document EffectLibrary
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	cfg := appconfig.Defaults()
	cfg.Macros = []appconfig.Macro{{ID: 210, Name: "Ember Rise", Mode: "host", Color: "green"}}
	old := cfg.Macros[0]
	document.Effects = append(document.Effects, document.Effects[0]) // collision inside clipboard too
	preview, err := PrepareClipboardEffects(cfg, document)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Macros) != 1 || !reflect.DeepEqual(old, cfg.Macros[0]) {
		t.Fatal("preview changed original catalog")
	}
	if preview.Effects[0].Name != "Ember Rise 2" || preview.Effects[3].Name != "Ember Rise 3" || preview.Effects[0].ID == preview.Effects[3].ID {
		t.Fatalf("unresolved collisions: %+v", preview.Effects)
	}
	if err := ImportEffectLibrary(preview, false, func(change func(*appconfig.Config) error) error { return change(&cfg) }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(old, cfg.Macros[0]) || cfg.Macros[1].Description != document.Effects[0].Description {
		t.Fatal("metadata or existing catalog changed")
	}
	if _, ok := cfg.EffectGroups["Infernal Cinema"]; !ok {
		t.Fatal("group missing")
	}
	for _, macro := range cfg.Macros[1:] {
		if _, err := compileMacro(macro); err != nil {
			t.Fatal(err)
		}
	}
	// The exported descriptors retain editable steps, not compiled commands.
	if !reflect.DeepEqual(cfg.Macros[1].Steps, document.Effects[0].Steps) {
		t.Fatal("steps lost")
	}
}

func TestClipboardInvalidEffectsLeaveCatalogIntact(t *testing.T) {
	cfg := appconfig.Defaults()
	before, _ := json.Marshal(cfg)
	invalid := []appconfig.MacroStep{
		{Kind: "motion", Value: 1},
		{Kind: "motion", Target: 2, Value: 1, DurationMS: 100},
		{Kind: "motion", Value: 1, DurationMS: 100, ActionIDs: []string{"seat.b.up"}},
		{Kind: "pwm", Target: 16},
		{Kind: "raw", Opcode: 255},
	}
	for _, step := range invalid {
		_, err := PrepareClipboardEffects(cfg, EffectLibrary{Effects: []EffectDescriptor{{ID: "1", Name: "Invalid", Kind: "sequence", Engine: "host", Steps: []appconfig.MacroStep{step}}}})
		if err == nil {
			t.Errorf("accepted %+v", step)
		}
	}
	after, _ := json.Marshal(cfg)
	if string(before) != string(after) {
		t.Fatal("invalid data modified config")
	}
}

func TestClipboardConflictingCommandsAndRepetition(t *testing.T) {
	zero := uint16(0)
	two := uint16(2)
	cases := [][]appconfig.MacroStep{
		{{Kind: "motion", Value: 1, DurationMS: 200}, {AtUS: 100000, Kind: "motion", Value: 2, DurationMS: 200}},
		{{Kind: "pwm", Target: 2, Value: 100}, {Kind: "pwm", Target: 2, Value: 500}},
		{{Kind: "rgb", Red: 50, Brightness: 100}, {Kind: "rgb", Blue: 50, Brightness: 100}},
		{{Kind: "relay", Target: 4, Value: 1, DurationMS: 100, RepeatCount: &two, RepeatIntervalMS: 50}},
		{{Kind: "relay", Target: 4, Value: 1, DurationMS: 100, RepeatCount: &zero}},
		{{Kind: "motion", Value: 1}, {AtUS: 70000000, Kind: "motion", Value: 0}},
	}
	for _, steps := range cases {
		doc := EffectLibrary{Effects: []EffectDescriptor{{ID: "1", Name: "Conflict", Kind: "sequence", Engine: "host", Steps: steps}}}
		if _, err := PrepareClipboardEffects(appconfig.Defaults(), doc); err == nil {
			t.Errorf("accepted conflict: %+v", steps)
		}
	}
}

func TestClipboardInfernalCinemaVirtualRun(t *testing.T) {
	raw, err := os.ReadFile("testdata/infernal-cinema-effects.json")
	if err != nil {
		t.Fatal(err)
	}
	var library EffectLibrary
	if err := json.Unmarshal(raw, &library); err != nil {
		t.Fatal(err)
	}
	config := appconfig.Defaults()
	plan, err := PrepareClipboardEffects(config, library)
	if err != nil {
		t.Fatal(err)
	}
	if err := ImportEffectLibrary(plan, false, func(change func(*appconfig.Config) error) error { return change(&config) }); err != nil {
		t.Fatal(err)
	}
	// Playback is simulated on a deterministic clock with an entirely local
	// dispatch sink. No controller connection or native command is created.
	for _, macro := range config.Macros {
		run, err := compileMacro(macro)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(0, 0)
		var seats virtualSeatPositions
		travel := 3 * time.Second
		var pwm uint16
		var brightness byte
		var relayEdges []int64
		count, err := runHostMacroWithClock(context.Background(), run, func(_ context.Context, opcode byte, payload []byte) error {
			switch opcode {
			case native.OpRelaySide:
				mask := byte(0)
				if payload[1] == 1 {
					mask = 2
				}
				if payload[1] == 2 {
					mask = 3
				}
				seats.observe(mask, now, travel)
			case native.OpPWMSet:
				pwm = binary.LittleEndian.Uint16(payload[1:])
			case native.OpStatusRGB:
				brightness = payload[3]
			case native.OpRelaySet:
				relayEdges = append(relayEdges, now.UnixMilli())
			default:
				t.Fatalf("unexpected virtual operation %x", opcode)
			}
			return nil
		}, func(_ int, delta int32, ok bool) {
			if !ok || delta != 0 {
				t.Fatal("virtual timeline lost timing")
			}
		}, func() time.Time { return now }, func(_ context.Context, due time.Time) error { now = due; return nil })
		if err != nil {
			t.Fatal(err)
		}
		switch macro.Name {
		case "Ember Rise":
			state := seats.snapshot(now, travel)
			if count != 10 || now.UnixMilli() != 500 || pwm != 0 || brightness != 0 || state.LeftPosition < 0.5999 || state.LeftPosition > 0.6001 || state.RightPosition != 0.5 || seats.traveling() {
				t.Fatalf("unexpected simulation: count=%d time=%d seat=%+v pwm=%d rgb=%d", count, now.UnixMilli(), state, pwm, brightness)
			}
		case "Ash Pulse":
			if !reflect.DeepEqual(relayEdges, []int64{0, 100, 600, 700}) {
				t.Fatalf("relay timing %v", relayEdges)
			}
		}
	}
	program := config.StripEffects[len(config.StripEffects)-1]
	frame := renderStripProgram(program.Program, program.DefaultPixels, 750*time.Millisecond)
	if len(frame) != 300 || frame[0] == 0 || frame[2] != 0 {
		t.Fatalf("unexpected virtual strip frame %v", frame[:min(len(frame), 3)])
	}
}

func TestClipboardCatalogNotificationCannotTriggerAutomation(t *testing.T) {
	event := Event{Kind: "effects.changed", Text: "Effects added to library", SuppressAutomation: true}
	for _, kind := range []string{"*", "effects.changed"} {
		if automationMatches(appconfig.AutomationMatch{Kind: kind}, event) {
			t.Fatalf("clipboard notification admitted %s automation", kind)
		}
	}
	event.SuppressAutomation = false
	if !automationMatches(appconfig.AutomationMatch{Kind: "effects.changed"}, event) {
		t.Fatal("ordinary event matching regressed")
	}
}
