package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/sensors"
)

func TestChanged(t *testing.T) {
	base := stats{CPU: cpuStat{Pct: 10}, Mem: memStat{Used: 50, Total: 100}}
	f := func(v float64) *float64 { return &v }
	cases := []struct {
		name string
		mod  func(*stats)
		want bool
	}{
		{"identical", func(*stats) {}, false},
		{"cpu small move", func(s *stats) { s.CPU.Pct = 13 }, false},
		{"cpu jump", func(s *stats) { s.CPU.Pct = 16 }, true},
		{"ram 1%", func(s *stats) { s.Mem.Used = 51 }, false},
		{"ram 3%", func(s *stats) { s.Mem.Used = 53 }, true},
		{"temp appears", func(s *stats) { s.CPU.TempC = f(50) }, true},
		{"gpu appears", func(s *stats) { s.GPU = []gpuStat{{Pct: 1}} }, true},
		{"net idle chatter", func(s *stats) { s.Net.RxBytesS = 5_000 }, false},
		{"net burst", func(s *stats) { s.Net.RxBytesS = 500_000 }, true},
	}
	for _, c := range cases {
		b := base
		c.mod(&b)
		if got := changed(&base, &b); got != c.want {
			t.Errorf("%s: changed=%v, want %v", c.name, got, c.want)
		}
	}

	a, b := base, base
	a.CPU.TempC, b.CPU.TempC = f(50), f(51)
	if changed(&a, &b) {
		t.Error("1°C move should not send")
	}
	b.CPU.TempC = f(53)
	if !changed(&a, &b) {
		t.Error("3°C move should send")
	}
}

func TestGameModeChangeSends(t *testing.T) {
	a, b := stats{GameMode: &gameState{}}, stats{GameMode: &gameState{On: true, By: "cs2.exe"}}
	if !changed(&a, &b) {
		t.Fatal("game mode flip should send immediately")
	}
}

func TestGameState(t *testing.T) {
	var g gameState
	step := func(desc string, f func(), wantOn bool, wantBy string) {
		t.Helper()
		f()
		if g.On != wantOn || g.By != wantBy {
			t.Fatalf("%s: got on=%v by=%q, want on=%v by=%q", desc, g.On, g.By, wantOn, wantBy)
		}
	}
	step("game starts → auto on", func() { g.scan("cs2.exe", true) }, true, "cs2.exe")
	step("game exits → auto off", func() { g.scan("", true) }, false, "")
	step("game again", func() { g.scan("cs2.exe", true) }, true, "cs2.exe")
	step("user turns it off mid-game", func() { g.setManual(false, "cs2.exe") }, false, "")
	step("still gaming → stays off (snoozed)", func() { g.scan("cs2.exe", true) }, false, "")
	step("game exits → snooze cleared", func() { g.scan("", true) }, false, "")
	step("next game → auto on again", func() { g.scan("cs2.exe", true) }, true, "cs2.exe")
	step("manual on overrides", func() { g.setManual(true, "cs2.exe") }, true, "manual")
	step("game exits → manual stays on", func() { g.scan("", true) }, true, "manual")
	step("manual off", func() { g.setManual(false, "") }, false, "")
	step("no games list → never auto", func() { g.scan("cs2.exe", false) }, false, "")
}

func TestCheckKill(t *testing.T) {
	req := killArgs{PID: 1234, Name: "chrome.exe", Start: 1700000000000}
	if err := checkKill(req, "Chrome.exe", req.Start); err != nil {
		t.Fatalf("same process (name case differs) should be allowed: %v", err)
	}
	bad := []struct {
		desc  string
		req   killArgs
		name  string
		start int64
	}{
		{"pid reused by another program", req, "notepad.exe", req.Start},
		{"same name, restarted (pid reuse)", req, "chrome.exe", req.Start + 1},
		{"protected", killArgs{PID: 800, Name: "lsass.exe", Start: 1}, "lsass.exe", 1},
		{"system pid", killArgs{PID: 4, Name: "System", Start: 1}, "System", 1},
	}
	for _, c := range bad {
		if checkKill(c.req, c.name, c.start) == nil {
			t.Errorf("%s: kill should be refused", c.desc)
		}
	}
}

func TestPickLHMTemp(t *testing.T) {
	// Trimmed real-world shape of LHM's data.json (newer version, with SensorId).
	const doc = `{"Text":"Sensor","Children":[{"Text":"MY-PC","Children":[
	  {"Text":"13th Gen Intel Core i9-13900","Children":[{"Text":"Temperatures","Children":[
	    {"Text":"CPU Core #1","Value":"61.0 °C","SensorId":"/intelcpu/0/temperature/0","Children":[]},
	    {"Text":"CPU Package","Value":"58,0 °C","SensorId":"/intelcpu/0/temperature/24","Children":[]}]}]},
	  {"Text":"NVIDIA GeForce RTX 4070","Children":[{"Text":"Temperatures","Children":[
	    {"Text":"GPU Core","Value":"72.0 °C","SensorId":"/gpu-nvidia/0/temperature/0","Children":[]}]}]}]}]}`
	var root lhmNode
	if err := json.Unmarshal([]byte(doc), &root); err != nil {
		t.Fatal(err)
	}
	if got := pickLHMTemp(root); got == nil || *got != 58 {
		t.Fatalf("want CPU Package 58 (comma decimal), got %v", got)
	}
	// Older LHM: no SensorId and no package sensor → hottest core under the CPU node, never the GPU.
	const old = `{"Text":"Sensor","Children":[{"Text":"Intel Core i5-12400","Children":[
	    {"Text":"CPU Core #1","Value":"44.0 °C","Children":[]},{"Text":"CPU Core #2","Value":"47.5 °C","Children":[]}]},
	  {"Text":"NVIDIA GeForce GTX 1650","Children":[{"Text":"GPU Core","Value":"80.0 °C","Children":[]}]}]}`
	root = lhmNode{}
	json.Unmarshal([]byte(old), &root)
	if got := pickLHMTemp(root); got == nil || *got != 47.5 {
		t.Fatalf("want hottest core 47.5, got %v", got)
	}

	// Over HTTP, through the sampler's cache: LHM up → 58; LHM down → unknown (nil), never 0.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(doc)) }))
	s := newSampler(nil, srv.URL+"/data.json")
	if got := s.cpuTemp(time.Now(), 10*time.Second); got == nil || *got != 58 {
		t.Fatalf("via HTTP: got %v", got)
	}
	srv.Close()
	if got := lhmCPUTemp(srv.URL + "/data.json"); got != nil {
		t.Fatalf("LHM down should be nil, got %v", *got)
	}
}

func TestKeepMount(t *testing.T) {
	for _, c := range []struct {
		goos, mount, fstype string
		want                bool
	}{
		{"darwin", "/System/Volumes/Data", "apfs", true},
		{"darwin", "/", "apfs", false}, // sealed system snapshot; Data stands in for it
		{"darwin", "/Volumes/Recovery", "apfs", false},
		{"darwin", "/Volumes/Preboot", "apfs", false},
		{"darwin", "/System/Volumes/VM", "apfs", false},
		{"darwin", "/Volumes/Backup SSD", "apfs", true}, // a real external drive
		{"linux", "/", "ext4", true},
		{"linux", "/snap/core/123", "squashfs", false},
		{"windows", "C:", "NTFS", true},
	} {
		if got := keepMount(c.goos, c.mount, c.fstype); got != c.want {
			t.Errorf("keepMount(%s, %q) = %v, want %v", c.goos, c.mount, got, c.want)
		}
	}
}

func TestParseNvidia(t *testing.T) {
	gs := parseNvidia("NVIDIA GeForce RTX 4070, 3, 41, 1200, 12282\r\n")
	if len(gs) != 1 || gs[0].Name != "NVIDIA GeForce RTX 4070" || gs[0].Pct != 3 || gs[0].TempC != 41 ||
		gs[0].MemUsed != 1200*mib || gs[0].MemTotal != 12282*mib {
		t.Fatalf("got %+v", gs)
	}
	if gs := parseNvidia("garbage\n"); len(gs) != 0 {
		t.Fatalf("garbage parsed as %+v", gs)
	}
}

func TestPickCPUTemp(t *testing.T) {
	got := pickCPUTemp([]sensors.TemperatureStat{
		{SensorKey: "nvme_composite", Temperature: 70}, // hotter, but not the CPU
		{SensorKey: "coretemp_package_id_0", Temperature: 48.26},
		{SensorKey: "coretemp_core_0", Temperature: 0}, // bogus reading
	})
	if got == nil || *got != 48.3 {
		t.Fatalf("got %v, want 48.3", got)
	}
	if pickCPUTemp([]sensors.TemperatureStat{{SensorKey: "acpitz", Temperature: 30}}) != nil {
		t.Fatal("non-CPU sensor should give nil, not a guess")
	}
}
