package kvm

import (
	"encoding/xml"
	"regexp"
	"strconv"
	"strings"
)

var mutterLogicalMonitorRe = regexp.MustCompile(`\(\s*-?\d+\s*,\s*-?\d+\s*,\s*([0-9]+(?:\.[0-9]+)?)\s*,\s*(?:uint32\s+)?\d+\s*,\s*(true|false)\s*,\s*\[`)

// parseMutterDisplayScale parses the active logical monitor scale from
// `gdbus call --session --dest org.gnome.Mutter.DisplayConfig ... GetCurrentState`.
// It prefers the primary monitor and falls back to the first valid logical monitor.
func parseMutterDisplayScale(out string) (float64, bool) {
	matches := mutterLogicalMonitorRe.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var fallback float64
	hasFallback := false
	for _, m := range matches {
		scale, err := strconv.ParseFloat(m[1], 64)
		if err != nil || scale <= 0 {
			continue
		}
		if m[2] == "true" {
			return ClampFloat(scale, 0.5, 4.0), true
		}
		if !hasFallback {
			fallback = scale
			hasFallback = true
		}
	}
	if hasFallback {
		return ClampFloat(fallback, 0.5, 4.0), true
	}
	return 0, false
}

type gnomeMonitorsXML struct {
	Configurations []struct {
		LogicalMonitors []struct {
			Scale   string `xml:"scale"`
			Primary string `xml:"primary"`
		} `xml:"logicalmonitor"`
	} `xml:"configuration"`
}

// parseMonitorsXMLScale parses GNOME's ~/.config/monitors.xml to determine the
// configured display scale even when no user D-Bus session is reachable.
func parseMonitorsXMLScale(data []byte) (float64, bool) {
	if len(data) == 0 {
		return 0, false
	}
	var doc gnomeMonitorsXML
	if err := xml.Unmarshal(data, &doc); err != nil {
		return 0, false
	}
	var fallback float64
	hasFallback := false
	for _, cfg := range doc.Configurations {
		for _, lm := range cfg.LogicalMonitors {
			scale, err := strconv.ParseFloat(strings.TrimSpace(lm.Scale), 64)
			if err != nil || scale <= 0 {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(lm.Primary), "yes") {
				return ClampFloat(scale, 0.5, 4.0), true
			}
			if !hasFallback {
				fallback = scale
				hasFallback = true
			}
		}
	}
	if hasFallback {
		return ClampFloat(fallback, 0.5, 4.0), true
	}
	return 0, false
}

// parseKDEGlobalsScale parses `[KScreen] ScaleFactor=<float>` from kdeglobals.
func parseKDEGlobalsScale(data []byte) (float64, bool) {
	if len(data) == 0 {
		return 0, false
	}
	inKScreen := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inKScreen = line == "[KScreen]"
			continue
		}
		if !inKScreen {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key != "ScaleFactor" {
			continue
		}
		val, err := strconv.ParseFloat(strings.TrimSpace(line[eq+1:]), 64)
		if err != nil || val <= 0 {
			return 0, false
		}
		return ClampFloat(val, 0.5, 4.0), true
	}
	return 0, false
}

// parseXftDPIScale parses `Xft.dpi: <dpi>` from `xrdb -query` output.
func parseXftDPIScale(out string) (float64, bool) {
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "Xft.dpi:") {
			continue
		}
		valStr := strings.TrimSpace(strings.TrimPrefix(line, "Xft.dpi:"))
		dpi, err := strconv.ParseFloat(valStr, 64)
		if err != nil || dpi <= 0 {
			return 0, false
		}
		return ClampFloat(dpi/96.0, 0.5, 4.0), true
	}
	return 0, false
}
