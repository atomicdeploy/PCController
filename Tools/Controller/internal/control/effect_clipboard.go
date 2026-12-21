package control

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"pccontroller.local/controller/internal/appconfig"
	"pccontroller.local/controller/internal/native"
)

// PrepareClipboardEffects builds an append-only document and validates it using
// the same configuration and sequence compiler as the effect catalog. The
// returned identities are the ones shown in the confirmation preview.
func PrepareClipboardEffects(config appconfig.Config, incoming EffectLibrary) (EffectLibrary, error) {
	if len(incoming.Effects) == 0 {
		return EffectLibrary{}, fmt.Errorf("clipboard contains no effects")
	}
	ids, names := map[string]bool{}, map[string]bool{}
	groups := map[string]string{}
	for _, effect := range ExportEffectLibrary(config).Effects {
		ids[strings.ToLower(effect.ID)] = true
		names[strings.ToLower(strings.TrimSpace(effect.Name))] = true
		if effect.Category != "" {
			groups[strings.ToLower(effect.Category)] = effect.Category
		}
	}
	for name := range config.EffectGroups {
		groups[strings.ToLower(name)] = name
	}
	result := EffectLibrary{Effects: make([]EffectDescriptor, 0, len(incoming.Effects)), Groups: map[string]appconfig.EffectGroup{}}
	groupNames := map[string]bool{}
	for name, group := range incoming.Groups {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || groupNames[key] {
			return EffectLibrary{}, fmt.Errorf("invalid or duplicate group %q", name)
		}
		groupNames[key] = true
		if _, exists := groups[key]; !exists {
			groups[key] = name
			result.Groups[name] = group
		}
	}
	for _, effect := range incoming.Effects {
		originalID := strings.TrimSpace(effect.ID)
		name := strings.TrimSpace(effect.Name)
		if originalID == "" || name == "" || len(name) > 64 || (effect.Reference != "" && effect.Reference != "effect:"+originalID) {
			return EffectLibrary{}, fmt.Errorf("effect %q requires a valid name, id and matching reference", effect.Name)
		}
		if effect.DurationMS < 0 || effect.BaseDurationMS < 0 {
			return EffectLibrary{}, fmt.Errorf("%s: duration must be nonnegative", effect.Name)
		}
		switch effect.Kind {
		case "sequence":
			if !reflect.DeepEqual(effect.Program, appconfig.StripProgram{}) || effect.DefaultFPS != 0 || effect.DefaultPixels != 0 {
				return EffectLibrary{}, fmt.Errorf("%s: sequence cannot contain a strip program", effect.Name)
			}
			id, err := strconv.ParseUint(originalID, 10, 8)
			if err != nil || strconv.FormatUint(id, 10) != originalID {
				return EffectLibrary{}, fmt.Errorf("invalid sequence ID %q", originalID)
			}
			if ids[originalID] {
				for id = 0; id <= 255 && ids[strconv.FormatUint(id, 10)]; id++ {
				}
				if id > 255 {
					return EffectLibrary{}, fmt.Errorf("no free sequence IDs")
				}
			}
			effect.ID = strconv.FormatUint(id, 10)
		case "strip-stream":
			effect.ID = clipboardUnique(originalID, 64, "-", ids)
		default:
			return EffectLibrary{}, fmt.Errorf("unsupported effect kind %q", effect.Kind)
		}
		ids[strings.ToLower(effect.ID)] = true
		effect.Reference = "effect:" + effect.ID
		effect.Name = clipboardUnique(name, 64, " ", names)
		names[strings.ToLower(effect.Name)] = true
		effect.Editable = true
		if effect.Kind == "strip-stream" && (len(effect.Steps) != 0 || (effect.Engine != "" && effect.Engine != "host") || len(effect.Properties) != 0) {
			return EffectLibrary{}, fmt.Errorf("%s: strip-stream must use its native host program", effect.Name)
		}
		if err := clipboardProperties(effect); err != nil {
			return EffectLibrary{}, fmt.Errorf("%s: %w", effect.Name, err)
		}
		if category := strings.TrimSpace(effect.Category); category != "" {
			key := strings.ToLower(category)
			if existing, ok := groups[key]; ok {
				effect.Category = existing
			} else {
				groups[key] = category
				result.Groups[category] = appconfig.EffectGroup{Icon: effect.GroupIcon}
				effect.Category = category
			}
		}
		// Existing group records are authoritative. Do not overwrite an icon
		// merely because an effect copied from another library included it.
		effect.GroupIcon = ""
		result.Effects = append(result.Effects, effect)
	}
	candidate := config
	if err := ImportEffectLibrary(result, false, func(change func(*appconfig.Config) error) error { return change(&candidate) }); err != nil {
		return EffectLibrary{}, err
	}
	if err := candidate.Validate(); err != nil {
		return EffectLibrary{}, err
	}
	for _, macro := range candidate.Macros[len(config.Macros):] {
		if err := validateClipboardProfile(config, macro); err != nil {
			return EffectLibrary{}, fmt.Errorf("%s: %w", macro.Name, err)
		}
		if err := validateClipboardSequence(macro); err != nil {
			return EffectLibrary{}, fmt.Errorf("%s: %w", macro.Name, err)
		}
	}
	// Return canonical definitions, including derived duration and metadata.
	catalog := ExportEffectLibrary(candidate).Effects
	imported := map[string]EffectDescriptor{}
	for _, effect := range catalog {
		imported[effect.Reference] = effect
	}
	for i, effect := range result.Effects {
		result.Effects[i] = imported[effect.Reference]
		result.Effects[i].GroupIcon = ""
	}
	return result, nil
}

// A configured profile's identity and mode must agree with authored native
// targets. An offline library with no board profile relies on the native
// numeric and semantic mapping checks, and retains runtime admission checks.
func validateClipboardProfile(config appconfig.Config, macro appconfig.Macro) error {
	if macro.BoardProfileKey != "" {
		for _, profile := range config.BoardProfiles {
			if profile.Key == macro.BoardProfileKey && appconfig.NormalizeBoardMode(profile.Mode) != appconfig.NormalizeBoardMode(macro.BoardProfileMode) {
				return fmt.Errorf("board profile %q has incompatible channel mapping", profile.Key)
			}
		}
	}
	if device := config.Connection.LastDevice; device != nil {
		identity := appconfig.ResolveBoardIdentity(device.SerialNumber, device.InstanceID, device.Port)
		if profile, ok := config.BoardProfiles[identity.Value]; ok && appconfig.NormalizeBoardMode(profile.Mode) == appconfig.BoardModeOrdinaryRelays {
			if macroNeedsMotionPermission(macro) && macro.BoardProfileMode != appconfig.BoardModeOrdinaryRelays {
				return fmt.Errorf("configured board profile uses ordinary relays; seat motion mapping unavailable")
			}
		}
	}
	return nil
}
func clipboardUnique(base string, limit int, separator string, used map[string]bool) string {
	if !used[strings.ToLower(base)] {
		return base
	}
	for i := 2; ; i++ {
		suffix := separator + strconv.Itoa(i)
		prefix := base[:min(len(base), limit-len(suffix))]
		candidate := strings.TrimSpace(prefix) + suffix
		if !used[strings.ToLower(candidate)] {
			return candidate
		}
	}
}

func clipboardProperties(effect EffectDescriptor) error {
	for key, value := range effect.Properties {
		switch key {
		case "color", "label", "lcd_message", "board_profile_key", "board_profile_mode":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s must be a string", key)
			}
		case "keep_outputs_on_cancel":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be boolean", key)
			}
		case "timing_tolerance_us":
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if _, err := strconv.ParseUint(string(encoded), 10, 32); err != nil {
				return fmt.Errorf("%s must be an unsigned integer", key)
			}
		default:
			return fmt.Errorf("unknown effect property %q", key)
		}
	}
	return nil
}

// Validate the native expanded run plan without a runner/device. Motion must
// have a bounded stop, and authored parallel writes cannot oppose each other.
func validateClipboardSequence(macro appconfig.Macro) error {
	if len(macro.Steps) == 0 {
		return nil
	} // editable empty native draft
	compiled := macro
	if compiled.Mode == "auto" {
		compiled.Mode = "host"
	}
	if _, err := compileMacro(compiled); err != nil {
		return err
	}
	expanded, err := expandEffectTimeline(macro)
	if err != nil {
		return err
	}
	if err := clipboardOverlaps(macro); err != nil {
		return err
	}
	type write struct {
		at    uint32
		value uint32
	}
	last := map[string]write{}
	moving := map[string]uint32{}
	for _, step := range expanded {
		writes, expected, err := clipboardWrites(step, macro.BoardProfileMode)
		if err != nil {
			return err
		}
		if len(step.ActionIDs) > 0 {
			for _, action := range step.ActionIDs {
				if !expected[action] {
					return fmt.Errorf("semantic action %q does not match the native command", action)
				}
			}
		}
		for key, value := range writes {
			previous, exists := last[key]
			seat := strings.HasPrefix(key, "seat.")
			// Native duration releases may coincide with the following start.
			if exists && previous.at == step.AtUS && previous.value != value && !(previous.value == 0 && (seat || strings.HasPrefix(key, "relay."))) {
				return fmt.Errorf("conflicting commands on %s at %d us", key, step.AtUS)
			}
			if seat {
				if start, active := moving[key]; active {
					if step.AtUS-start > 65535*1000 {
						return fmt.Errorf("%s motion exceeds the native 65535 ms cue limit", key)
					}
					if value == 0 {
						delete(moving, key)
					} else if previous.value != value {
						return fmt.Errorf("%s reverses without a stop", key)
					}
				} else if value != 0 {
					moving[key] = step.AtUS
				}
			}
			last[key] = write{step.AtUS, value}
		}
	}
	if len(moving) != 0 {
		return fmt.Errorf("motion must end with an explicit or duration-generated stop")
	}
	return nil
}

// Native command targets are zero-based; semantic relay labels are one-based.
// A mask and an individual relay/motion operation occupy the same resources.
func clipboardWrites(step appconfig.MacroStep, profile string) (map[string]uint32, map[string]bool, error) {
	values := map[string]uint32{}
	expected := map[string]bool{}
	put := func(key string, value uint32, action string) {
		values[key] = value
		if action != "" {
			expected[key+"."+action] = true
		}
	}
	relay := func(target byte, value uint32) {
		put(fmt.Sprintf("relay.%d", target+1), value, []string{"off", "on"}[value])
	}
	seat := func(target byte, value uint32) {
		put([]string{"seat.a", "seat.b"}[target], value, []string{"stop", "up", "down"}[value])
	}
	color := uint32(step.Red)<<24 | uint32(step.Green)<<16 | uint32(step.Blue)<<8 | uint32(step.Brightness)
	switch strings.ToLower(strings.TrimSpace(step.Kind)) {
	case "motion", "side":
		if profile == appconfig.BoardModeOrdinaryRelays {
			return nil, nil, fmt.Errorf("motion requires cinema-seat-motion mapping")
		}
		seat(step.Target, uint32(step.Value))
	case "relay":
		if step.Target < 4 && profile != appconfig.BoardModeOrdinaryRelays {
			return nil, nil, fmt.Errorf("relay.%d requires ordinary-relays mapping; use seat motion for cinema", step.Target+1)
		}
		relay(step.Target, uint32(step.Value))
	case "relay-mask", "relays-off":
		mask := uint32(step.Value)
		if profile == "" && mask&15 != 0 {
			return nil, nil, fmt.Errorf("relay mask requires an explicit board profile mapping")
		}
		firstRelay := byte(0)
		if profile != appconfig.BoardModeOrdinaryRelays {
			firstRelay = 4
			for side := byte(0); side < 2; side++ {
				state := uint32(0)
				if mask&(2<<(side*2)) != 0 {
					state = 1 + ((mask >> (side * 2)) & 1)
				}
				seat(side, state)
			}
		}
		for target := firstRelay; target < 8; target++ {
			relay(target, (mask>>target)&1)
		}
	case "pwm", "mosfet":
		key := fmt.Sprintf("pwm.%d", step.Target)
		put(key, uint32(step.Value), "set")
		if step.Value == 0 {
			expected[key+".off"] = true
		} else {
			expected[key+".on"] = true
		}
	case "pwm-off":
		for target := 0; target < 16; target++ {
			put(fmt.Sprintf("pwm.%d", target), 0, "off")
		}
	case "rgb", "status-led":
		put("rgb", color, "set")
	case "addressable", "ws2812":
		if step.Target == native.AddressableLEDFill {
			for pixel := byte(0); pixel <= native.AddressableLEDMaxPixel; pixel++ {
				put(fmt.Sprintf("strip.%d", pixel), color, "set")
			}
		} else {
			put(fmt.Sprintf("strip.%d", step.Target), color, "set")
		}
	case "raw", "opcode":
		return nil, nil, fmt.Errorf("raw commands cannot be mapped safely for clipboard import")
	}
	return values, expected, nil
}

// Check duration-based writes before flattening curves and release edges.
// Repeating intervals are start-to-start and may not overlap a write to the
// same output. Different resources can start together for synchronized cues.
func clipboardOverlaps(macro appconfig.Macro) error {
	type span struct{ start, end uint32 }
	spans := map[string][]span{}
	for _, step := range macro.Steps {
		keys, _, err := clipboardWrites(step, macro.BoardProfileMode)
		if err != nil {
			return err
		}
		count, interval, _, err := step.Repetition()
		if err != nil {
			return err
		}
		width := uint32(step.DurationMS) * 1000
		switch strings.ToLower(step.Kind) {
		case "relay", "motion", "side":
			if step.Value == 0 {
				width = 0
			}
		case "pwm", "mosfet":
			if step.ToValue == nil {
				width = 0
			}
		case "rgb", "status-led", "addressable", "ws2812":
			if step.ToRed == nil && step.ToGreen == nil && step.ToBlue == nil && step.ToBrightness == nil {
				width = 0
			}
		default:
			width = 0
		}
		for key := range keys {
			for repeat := uint16(0); repeat < count; repeat++ {
				start := step.AtUS + uint32(repeat)*interval
				spans[key] = append(spans[key], span{start, start + width})
			}
		}
	}
	for key, points := range spans {
		sort.SliceStable(points, func(i, j int) bool {
			if points[i].start == points[j].start {
				return points[i].end > points[j].end
			}
			return points[i].start < points[j].start
		})
		var end uint32
		for _, point := range points {
			if point.start < end {
				return fmt.Errorf("overlapping cues on %s at %d us", key, point.start)
			}
			end = max(end, point.end)
		}
	}
	return nil
}
