package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// LibreHardwareMonitor (LHM) gives Windows CPU temperatures, which Windows itself doesn't expose to normal programs.
// With Options → Remote Web Server on, it serves a sensor tree at http://127.0.0.1:8085/data.json.

type lhmNode struct {
	Text     string    `json:"Text"`
	Value    string    `json:"Value"`    // e.g. "45.0 °C" (or "45,0 °C" with a comma decimal separator)
	SensorID string    `json:"SensorId"` // newer LHM only, e.g. "/intelcpu/0/temperature/14"
	Children []lhmNode `json:"Children"`
}

var lhmClient = &http.Client{Timeout: 2 * time.Second}

func lhmCPUTemp(url string) *float64 {
	resp, err := lhmClient.Get(url)
	if err != nil {
		return nil // LHM not running: report "unknown", not 0
	}
	defer resp.Body.Close()
	var root lhmNode
	if json.NewDecoder(resp.Body).Decode(&root) != nil {
		return nil
	}
	return pickLHMTemp(root)
}

// pickLHMTemp prefers the package sensor ("CPU Package" on Intel, "Core (Tctl/Tdie)" on AMD).
// Without one, it takes the hottest temperature under a CPU. It never guesses from GPU or disk sensors.
func pickLHMTemp(root lhmNode) *float64 {
	var pkg, hottest *float64
	var walk func(n lhmNode, inCPU bool)
	walk = func(n lhmNode, inCPU bool) {
		inCPU = inCPU || strings.Contains(strings.ToLower(n.SensorID), "cpu/") || isCPUName(n.Text)
		if v, ok := parseCelsius(n.Value); ok && len(n.Children) == 0 {
			switch {
			case n.Text == "CPU Package" || n.Text == "Core (Tctl/Tdie)" || n.Text == "Package":
				if inCPU && pkg == nil {
					pkg = &v
				}
			case inCPU && (hottest == nil || v > *hottest):
				hottest = &v
			}
		}
		for _, c := range n.Children {
			walk(c, inCPU)
		}
	}
	walk(root, false)
	if pkg != nil {
		return pkg
	}
	return hottest
}

// isCPUName spots the CPU's hardware node in older LHM output, which has no SensorId.
func isCPUName(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "intel core") || strings.Contains(s, "amd ryzen") || strings.HasPrefix(s, "13th gen intel") ||
		strings.HasPrefix(s, "12th gen intel") || strings.HasPrefix(s, "14th gen intel") || strings.Contains(s, "intel(r) core")
}

func parseCelsius(v string) (float64, bool) {
	num, ok := strings.CutSuffix(strings.TrimSpace(v), "°C")
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(num), ",", "."), 64)
	if err != nil || f <= 0 || f > 125 {
		return 0, false
	}
	return round1(f), true
}
