//go:build windows && !no_native_gui

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"pccontroller.local/controller/internal/appconfig"
	"pccontroller.local/controller/internal/control"
	"strings"
	"testing"
)

func TestNativeEffectLibraryFileRoundTripNeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "effects.json")
	library := control.EffectLibrary{Effects: []control.EffectDescriptor{{Reference: "effect:1", ID: "1", Name: "Scene", Kind: "sequence", Steps: []appconfig.MacroStep{{Kind: "relay", Target: 4, Value: 1}}}}, Groups: map[string]appconfig.EffectGroup{"Scenes": {Icon: "sparkles"}}}
	if err := nativeWriteEffectLibrary(path, library); err != nil {
		t.Fatal(err)
	}
	got, err := nativeReadEffectLibrary(path)
	if err != nil || len(got.Effects) != 1 || got.Effects[0].Name != "Scene" || got.Groups["Scenes"].Icon != "sparkles" {
		t.Fatal("file roundtrip failed", err)
	}
	library.Effects[0].Name = "Must not overwrite"
	if err := nativeWriteEffectLibrary(path, library); err == nil {
		t.Fatal("existing export overwritten")
	}
	got, err = nativeReadEffectLibrary(path)
	if err != nil || got.Effects[0].Name != "Scene" {
		t.Fatal("original export lost")
	}
	for _, bad := range []string{`{"effects":[],"unknown":true}`, `{"effects":[]} {"effects":[]}`} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := nativeReadEffectLibrary(path); err == nil {
			t.Fatal("invalid library accepted")
		}
	}
}
func TestNativeEffectFolderRenameIsIsolatedAndPreservesCueTargets(t *testing.T) {
	library := control.EffectLibrary{Effects: []control.EffectDescriptor{{Reference: "effect:1", Name: "Scene", Kind: "sequence", Category: "Old", GroupIcon: "old-icon", Steps: []appconfig.MacroStep{{Kind: "pwm", Target: 3, Value: 4095}}}}, Groups: map[string]appconfig.EffectGroup{"Old": {Icon: "old-icon"}, "Other": {Icon: "folder"}}}
	next, err := nativeRenameEffectGroup(library, "Old", "New", "sun", false)
	if err != nil || next.Effects[0].Category != "New" || next.Groups["New"].Icon != "sun" || next.Effects[0].Steps[0].Target != 3 {
		t.Fatal("rename lost definition", err)
	}
	if library.Effects[0].Category != "Old" || library.Groups["Old"].Icon != "old-icon" {
		t.Fatal("draft rename mutated input")
	}
	if _, err := nativeRenameEffectGroup(library, "Old", "other", "", false); err == nil {
		t.Fatal("case-insensitive folder collision accepted")
	}
}

func TestNativeEffectLibraryClipboardPreviewDoesNotDispatch(t *testing.T) {
	current := nativeEffectLibrary{ETag: strings.Repeat("a", 64), Library: control.EffectLibrary{Effects: []control.EffectDescriptor{{Reference: "effect:1", ID: "1", Name: "Old", Kind: "sequence", Engine: "host"}}}}
	calls := 0
	p := nativePages{rpc: func(_ context.Context, method string, params, result any) error {
		switch method {
		case "controller.effects.library.get":
		case "controller.effects.library.set":
			v := params.(map[string]any)
			if v["mode"] != "append-preview" || v["if_match"] != current.ETag {
				t.Fatalf("unexpected write %+v", v)
			}
			calls++
			preview := nativeEffectLibrary{ETag: current.ETag, Library: control.EffectLibrary{Effects: []control.EffectDescriptor{{Reference: "effect:0", ID: "0", Name: "Old 2", Kind: "sequence", Engine: "host"}}}}
			b, _ := json.Marshal(preview)
			return json.Unmarshal(b, result)
		default:
			t.Fatalf("clipboard invoked %s", method)
		}
		b, _ := json.Marshal(current)
		return json.Unmarshal(b, result)
	}}
	copied, err := p.nativeEffectClipboard(context.Background(), "clipboard-copy-selected", map[string]string{"selected_references": "effect:1"})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := p.nativeEffectClipboard(context.Background(), "clipboard-preview", map[string]string{"clipboard_text": copied.ClipboardText})
	if err != nil || calls != 1 || !strings.Contains(preview.ClipboardPreview, "Old 2 (from Old)") {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	if current.Library.Effects[0].Name != "Old" {
		t.Fatal("preview mutated catalog")
	}
}
