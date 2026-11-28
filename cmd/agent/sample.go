package main

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	psnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/shirou/gopsutil/v4/sensors"
)

// Tuning knobs: what counts as "changed enough to send", and how often the costly samplers run.
const (
	gpuEvery  = 10 * time.Second // nvidia-smi is a process spawn
	slowEvery = 30 * time.Second // process list + disks: the most expensive calls on Windows
	topN      = 8

	cpuDelta  = 5.0    // percentage points
	memDelta  = 0.02   // fraction of total RAM
	tempDelta = 2.0    // °C
	netFloor  = 10_000 // bytes/s; changes smaller than this never trigger a send
	netDelta  = 0.2    // relative change

	mib = 1 << 20
)

type stats struct {
	Type   string     `json:"type"`
	TS     int64      `json:"ts"`
	CPU    cpuStat    `json:"cpu"`
	Mem    memStat    `json:"mem"`
	GPU    []gpuStat  `json:"gpu,omitempty"`
	Disk   []diskStat `json:"disk,omitempty"`
	Net    netStat    `json:"net"`
	Uptime uint64     `json:"uptime_s"`
	Procs  []procStat `json:"procs,omitempty"`

	GameMode *gameState `json:"game_mode,omitempty"` // nil when game mode isn't configured
}

type cpuStat struct {
	Pct   float64  `json:"pct"`
	TempC *float64 `json:"temp_c,omitempty"` // nil = unknown, which is different from 0°C
}
type memStat struct {
	Used  uint64 `json:"used"`
	Total uint64 `json:"total"`
}
type gpuStat struct {
	Name     string  `json:"name"`
	Pct      float64 `json:"pct"`
	TempC    float64 `json:"temp_c"`
	MemUsed  uint64  `json:"mem_used"`
	MemTotal uint64  `json:"mem_total"`
}
type diskStat struct {
	Mount string `json:"mount"`
	Used  uint64 `json:"used"`
	Total uint64 `json:"total"`
}
type netStat struct {
	RxBytesS float64 `json:"rx_bytes_s"`
	TxBytesS float64 `json:"tx_bytes_s"`
}
type procStat struct {
	PID   int32   `json:"pid"`
	Name  string  `json:"name"`
	CPU   float64 `json:"cpu"`   // % of the whole machine, like Task Manager
	Mem   uint64  `json:"mem"`   // RSS bytes
	Start int64   `json:"start"` // create time, ms since epoch; sent back with kill so a reused pid can't be hit
}

// sampler caches the slow readings between ticks and keeps the counters needed for rates.
type sampler struct {
	nvidiaSMI string

	gpu   []gpuStat
	gpuAt time.Time

	procs   []procStat
	disks   []diskStat
	slowAt  time.Time
	procCPU map[int32]float64 // pid → cumulative CPU seconds at the last slow tick

	lhmURL  string // LibreHardwareMonitor data.json, "" = not used
	lhmTemp *float64
	lhmAt   time.Time

	games map[string]bool // lowercase exe names that count as a game
	game  string          // the game found by the last scan, "" if none

	rx, tx uint64
	netAt  time.Time
}

func newSampler(games []string, lhmURL string) *sampler {
	s := &sampler{procCPU: map[int32]float64{}, games: map[string]bool{}, lhmURL: lhmURL}
	for _, g := range games {
		s.games[strings.ToLower(g)] = true
	}
	s.nvidiaSMI, _ = exec.LookPath("nvidia-smi")
	cpu.Percent(0, false) // the first call only sets the baseline
	return s
}

// sample takes one snapshot. scanned reports whether this tick also ran the process scan (s.game is fresh).
// While gaming, the costly samplers run half or a third as often.
func (s *sampler) sample(gaming bool) (st *stats, scanned bool) {
	now := time.Now()
	gpuEvery, slowEvery := gpuEvery, slowEvery
	if gaming {
		gpuEvery, slowEvery = 3*gpuEvery, 2*slowEvery
	}
	st = &stats{Type: "stats", TS: now.Unix()}

	if p, err := cpu.Percent(0, false); err == nil && len(p) > 0 {
		st.CPU.Pct = round1(p[0])
	}
	st.CPU.TempC = s.cpuTemp(now, gpuEvery)
	if m, err := mem.VirtualMemory(); err == nil {
		st.Mem = memStat{m.Used, m.Total}
	}
	st.Uptime, _ = host.Uptime()
	st.Net = s.net(now)

	if s.nvidiaSMI != "" && now.Sub(s.gpuAt) >= gpuEvery {
		s.gpu, s.gpuAt = nvidiaGPUs(s.nvidiaSMI), now
	}
	if prev := s.slowAt; now.Sub(prev) >= slowEvery {
		s.slowAt = now
		s.disks = disks()
		s.topProcs(prev, now)
		scanned = true
	}
	st.GPU, st.Disk, st.Procs = s.gpu, s.disks, s.procs
	return st, scanned
}

// changed reports whether b differs enough from the last sent snapshot a to be worth sending.
// Disks and processes are ignored here; the 30s heartbeat carries them.
func changed(a, b *stats) bool {
	if math.Abs(a.CPU.Pct-b.CPU.Pct) >= cpuDelta {
		return true
	}
	if b.Mem.Total > 0 && math.Abs(float64(a.Mem.Used)-float64(b.Mem.Used))/float64(b.Mem.Total) >= memDelta {
		return true
	}
	if tempMoved(a.CPU.TempC, b.CPU.TempC) || len(a.GPU) != len(b.GPU) {
		return true
	}
	if (a.GameMode == nil) != (b.GameMode == nil) || a.GameMode != nil && *a.GameMode != *b.GameMode {
		return true
	}
	for i := range b.GPU {
		if math.Abs(a.GPU[i].Pct-b.GPU[i].Pct) >= cpuDelta || math.Abs(a.GPU[i].TempC-b.GPU[i].TempC) >= tempDelta {
			return true
		}
	}
	return netMoved(a.Net.RxBytesS, b.Net.RxBytesS) || netMoved(a.Net.TxBytesS, b.Net.TxBytesS)
}

func tempMoved(a, b *float64) bool {
	if a == nil || b == nil {
		return (a == nil) != (b == nil)
	}
	return math.Abs(*a-*b) >= tempDelta
}

func netMoved(a, b float64) bool {
	d := math.Abs(a - b)
	return d >= netFloor && d >= netDelta*math.Max(a, b)
}

func (s *sampler) net(now time.Time) netStat {
	ifs, err := psnet.IOCounters(true)
	if err != nil {
		return netStat{}
	}
	var rx, tx uint64
	for _, i := range ifs {
		n := strings.ToLower(i.Name)
		if n == "lo" || n == "lo0" || strings.HasPrefix(n, "loopback") {
			continue
		}
		rx += i.BytesRecv
		tx += i.BytesSent
	}
	var out netStat
	// Counters can go backwards when an adapter disappears; report 0 for that one tick.
	if dt := now.Sub(s.netAt).Seconds(); !s.netAt.IsZero() && dt > 0 && rx >= s.rx && tx >= s.tx {
		out = netStat{round1(float64(rx-s.rx) / dt), round1(float64(tx-s.tx) / dt)}
	}
	s.rx, s.tx, s.netAt = rx, tx, now
	return out
}

// cpuTemp reads LibreHardwareMonitor when lhm_url is set (on the GPU's schedule, since it's an HTTP call),
// otherwise the OS sensors. Windows has no usable built-in source: WMI thermal zones need admin and are
// usually fake, so without LHM it reports "unknown".
func (s *sampler) cpuTemp(now time.Time, every time.Duration) *float64 {
	if s.lhmURL != "" {
		if now.Sub(s.lhmAt) >= every {
			s.lhmTemp, s.lhmAt = lhmCPUTemp(s.lhmURL), now
		}
		return s.lhmTemp
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	ts, _ := sensors.SensorsTemperatures() // can return partial results along with an error
	return pickCPUTemp(ts)
}

// pickCPUTemp returns the hottest CPU-looking sensor. It returns nil rather than guessing from other sensors.
func pickCPUTemp(ts []sensors.TemperatureStat) *float64 {
	var best *float64
	for _, t := range ts {
		k := strings.ToLower(t.SensorKey)
		if t.Temperature <= 0 || t.Temperature > 125 {
			continue
		}
		// coretemp "package" (Intel), k10temp "tctl" (AMD), "tdie" (Apple), "cpu_thermal" (ARM boards)
		if !strings.Contains(k, "package") && !strings.Contains(k, "tctl") && !strings.Contains(k, "tdie") && !strings.Contains(k, "cpu") {
			continue
		}
		if best == nil || t.Temperature > *best {
			v := round1(t.Temperature)
			best = &v
		}
	}
	return best
}

func nvidiaGPUs(bin string) []gpuStat {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := noWindow(exec.CommandContext(ctx, bin,
		"--query-gpu=name,utilization.gpu,temperature.gpu,memory.used,memory.total",
		"--format=csv,noheader,nounits")).Output()
	if err != nil {
		return nil
	}
	return parseNvidia(string(out))
}

func parseNvidia(out string) []gpuStat {
	var gs []gpuStat
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) != 5 {
			continue
		}
		num := func(i int) float64 { v, _ := strconv.ParseFloat(strings.TrimSpace(f[i]), 64); return v } // "[N/A]" → 0
		gs = append(gs, gpuStat{
			Name: strings.TrimSpace(f[0]), Pct: num(1), TempC: num(2),
			MemUsed: uint64(num(3) * mib), MemTotal: uint64(num(4) * mib),
		})
	}
	return gs
}

func disks() []diskStat {
	parts, err := disk.Partitions(false)
	if err != nil {
		return nil
	}
	// The macOS data volume goes first, so it wins the container dedupe below and gets labelled "/".
	isData := func(p disk.PartitionStat) int {
		if p.Mountpoint == "/System/Volumes/Data" {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(parts, func(a, b disk.PartitionStat) int { return cmp.Compare(isData(a), isData(b)) })
	var out []diskStat
	seen := map[string]bool{}
	for _, p := range parts {
		if seen[p.Device] || !keepMount(runtime.GOOS, p.Mountpoint, p.Fstype) {
			continue
		}
		u, err := disk.Usage(p.Mountpoint)
		if err != nil || u.Total == 0 { // e.g. an empty card reader
			continue
		}
		// APFS volumes in one container all report the container's size and free space, so a system
		// volume mounted under /Volumes looks like a copy of "/". Same total + free = same disk.
		container := fmt.Sprintf("apfs:%d/%d", u.Total, u.Free)
		if runtime.GOOS == "darwin" && seen[container] {
			continue
		}
		seen[p.Device], seen[container] = true, true
		mount := p.Mountpoint
		if mount == "/System/Volumes/Data" {
			mount = "/" // on macOS the data volume is what "my disk" means; the sealed / reports ~10 GB used
		}
		out = append(out, diskStat{mount, u.Used, u.Total})
	}
	return out
}

// APFS system volumes that can show up under /Volumes (Recovery is mounted there on some Macs).
var macSystemVolumes = map[string]bool{"Recovery": true, "Preboot": true, "VM": true, "Update": true,
	"xarts": true, "iSCPreboot": true, "Hardware": true}

func keepMount(goos, mount, fstype string) bool {
	switch fstype {
	case "squashfs", "tmpfs", "devtmpfs", "overlay", "autofs", "nullfs":
		return false
	}
	if goos == "darwin" {
		name, under := strings.CutPrefix(mount, "/Volumes/")
		return mount == "/System/Volumes/Data" || under && !macSystemVolumes[name]
	}
	return !strings.HasPrefix(mount, "/snap/") && !strings.HasPrefix(mount, "/boot")
}

// topProcs works out each process's CPU use over the last interval from the change in its cumulative
// CPU time. (gopsutil's CPUPercent is an average over the process's whole life.)
// It looks up name and memory only for the top N, which keeps the Windows cost low.
func (s *sampler) topProcs(prev, now time.Time) {
	ps, err := process.Processes()
	if err != nil {
		return
	}
	dt := now.Sub(prev).Seconds() * float64(runtime.NumCPU())
	first := prev.IsZero()

	type ranked struct {
		p   *process.Process
		cpu float64
	}
	var rs []ranked
	cur := make(map[int32]float64, len(ps))
	game := ""
	for _, p := range ps {
		// Look at names before Times(): anti-cheat games block the handle Times() needs, but not the name.
		if len(s.games) > 0 && game == "" {
			if n, err := p.Name(); err == nil && s.games[strings.ToLower(n)] {
				game = n
			}
		}
		t, err := p.Times()
		if err != nil { // protected/system process
			continue
		}
		total := t.User + t.System
		cur[p.Pid] = total
		// ponytail: keyed by PID only; a PID reused within 30s shows one odd reading. Phase 2 kill uses start time.
		if was, ok := s.procCPU[p.Pid]; ok && !first && total >= was {
			rs = append(rs, ranked{p, (total - was) / dt * 100})
		}
	}
	s.procCPU = cur
	s.game = game

	slices.SortFunc(rs, func(a, b ranked) int { return cmp.Compare(b.cpu, a.cpu) })
	procs := make([]procStat, 0, topN)
	for _, r := range rs[:min(topN, len(rs))] {
		name, _ := r.p.Name()
		var rss uint64
		if mi, err := r.p.MemoryInfo(); err == nil {
			rss = mi.RSS
		}
		start, _ := r.p.CreateTime()
		procs = append(procs, procStat{r.p.Pid, name, round1(r.cpu), rss, start})
	}
	s.procs = procs // a new slice, so snapshots that were already sent never change under us
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
