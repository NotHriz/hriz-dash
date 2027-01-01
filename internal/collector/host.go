package collector

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HostMetrics contains a single point-in-time host telemetry snapshot.
type HostMetrics struct {
	Hostname       string         `json:"hostname"`
	OS             string         `json:"os"`
	UptimeSeconds  int64          `json:"uptime_seconds"`
	CPUPercent     float64        `json:"cpu_percent"`
	Load1          float64        `json:"load_1"`
	Load5          float64        `json:"load_5"`
	Load15         float64        `json:"load_15"`
	MemTotalBytes  uint64         `json:"mem_total_bytes"`
	MemUsedBytes   uint64         `json:"mem_used_bytes"`
	MemAvailBytes  uint64         `json:"mem_avail_bytes"`
	MemUsedPercent float64        `json:"mem_used_percent"`
	CPUTempC       *float64       `json:"cpu_temp_c"`
	FanRPM         *int           `json:"fan_rpm"`
	Power          *PowerMetrics  `json:"power"`
	Network        NetworkMetrics `json:"network"`
}

// PowerMetrics describes laptop AC and battery ("built-in UPS") status.
type PowerMetrics struct {
	ACOnline       bool   `json:"ac_online"`
	OnBattery      bool   `json:"on_battery"`
	BatteryPercent int    `json:"battery_percent"`
	BatteryStatus  string `json:"battery_status"`
}

// NetworkMetrics holds primary LAN/Wi-Fi and optional VPN interface telemetry.
type NetworkMetrics struct {
	Primary *IfaceMetrics `json:"primary,omitempty"`
	VPN     *IfaceMetrics `json:"vpn,omitempty"`
}

// IfaceMetrics holds link status, throughput, and optional Wi-Fi signal data.
type IfaceMetrics struct {
	Name           string  `json:"name"`
	Up             bool    `json:"up"`
	RxBytesPerSec  float64 `json:"rx_bytes_per_sec"`
	TxBytesPerSec  float64 `json:"tx_bytes_per_sec"`
	WifiDBM        *int    `json:"wifi_dbm,omitempty"`
	WifiQualityPct *int    `json:"wifi_quality_pct,omitempty"`
}

// HostOptions configures filesystem roots and watched network interfaces.
type HostOptions struct {
	ProcRoot     string
	SysRoot      string
	HostRoot     string
	DisplayName  string
	PrimaryIface string
	VPNIface     string
	Now          func() time.Time
}

type netCounter struct {
	rxBytes uint64
	txBytes uint64
	at      time.Time
}

// HostCollector reads Linux /proc and /sys metrics with delta state for CPU and network rates.
type HostCollector struct {
	opts HostOptions
	now  func() time.Time

	mu          sync.Mutex
	prevCPUBusy uint64
	prevCPUTot  uint64
	hasPrevCPU  bool
	prevNet     map[string]netCounter
}

// NewHostCollector constructs a HostCollector and primes initial CPU and network counters.
func NewHostCollector(opts HostOptions) *HostCollector {
	opts.ProcRoot = resolveRoot(opts.ProcRoot, "/proc")
	opts.SysRoot = resolveRoot(opts.SysRoot, "/sys")
	opts.HostRoot = resolveRoot(opts.HostRoot, "/")
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	hc := &HostCollector{
		opts:    opts,
		now:     nowFn,
		prevNet: make(map[string]netCounter, 2),
	}

	hc.primeCounters()
	return hc
}

func resolveRoot(preferred, fallback string) string {
	if preferred != "" {
		if info, err := os.Stat(preferred); err == nil && info.IsDir() {
			return preferred
		}
	}
	return fallback
}

func (hc *HostCollector) primeCounters() {
	now := hc.now()
	if busy, total, ok := hc.readCPUTicks(); ok {
		hc.prevCPUBusy = busy
		hc.prevCPUTot = total
		hc.hasPrevCPU = true
	}
	devMap := hc.readNetDev()
	for _, iface := range []string{hc.opts.PrimaryIface, hc.opts.VPNIface} {
		if iface == "" {
			continue
		}
		if raw, ok := devMap[iface]; ok {
			hc.prevNet[iface] = netCounter{rxBytes: raw[0], txBytes: raw[1], at: now}
		}
	}
}

// UpdateConfig updates hot-reloadable host display and network interface settings.
// CPU delta counters and unchanged interface counters are preserved; removed interfaces
// are pruned from the network delta cache.
func (hc *HostCollector) UpdateConfig(displayName, primaryIface, vpnIface string) {
	displayName = strings.TrimSpace(displayName)
	primaryIface = strings.TrimSpace(primaryIface)
	vpnIface = strings.TrimSpace(vpnIface)

	hc.mu.Lock()
	hc.opts.DisplayName = displayName
	hc.opts.PrimaryIface = primaryIface
	hc.opts.VPNIface = vpnIface
	for iface := range hc.prevNet {
		if iface != primaryIface && iface != vpnIface {
			delete(hc.prevNet, iface)
		}
	}
	hc.mu.Unlock()
}

// Collect samples all host metrics from /proc, /sys, and host /etc.
func (hc *HostCollector) Collect() HostMetrics {
	var m HostMetrics
	m.Hostname = hc.readHostname()
	m.OS = hc.readOSRelease()
	m.UptimeSeconds = hc.readUptime()
	m.Load1, m.Load5, m.Load15 = hc.readLoadAvg()
	m.MemTotalBytes, m.MemUsedBytes, m.MemAvailBytes, m.MemUsedPercent = hc.readMemInfo()
	m.CPUPercent = hc.sampleCPUPercent()
	m.CPUTempC = hc.readCPUTemp()
	m.FanRPM = hc.readFanRPM()
	m.Power = hc.readPower()
	m.Network = hc.sampleNetwork()
	return m
}

func (hc *HostCollector) readHostname() string {
	hc.mu.Lock()
	displayName := hc.opts.DisplayName
	hc.mu.Unlock()
	if s := strings.TrimSpace(displayName); s != "" {
		return s
	}
	if b, err := os.ReadFile(filepath.Join(hc.opts.HostRoot, "etc", "hostname")); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "server"
}

func (hc *HostCollector) readOSRelease() string {
	b, err := os.ReadFile(filepath.Join(hc.opts.HostRoot, "etc", "os-release"))
	if err != nil {
		return "Linux"
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			val := strings.TrimPrefix(line, "PRETTY_NAME=")
			val = strings.Trim(val, `"'`)
			if val != "" {
				return val
			}
		}
	}
	return "Linux"
}

func (hc *HostCollector) readUptime() int64 {
	b, err := os.ReadFile(filepath.Join(hc.opts.ProcRoot, "uptime"))
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || v < 0 {
		return 0
	}
	return int64(v)
}

func (hc *HostCollector) readLoadAvg() (float64, float64, float64) {
	b, err := os.ReadFile(filepath.Join(hc.opts.ProcRoot, "loadavg"))
	if err != nil {
		return 0, 0, 0
	}
	fields := strings.Fields(string(b))
	if len(fields) < 3 {
		return 0, 0, 0
	}
	l1, _ := strconv.ParseFloat(fields[0], 64)
	l5, _ := strconv.ParseFloat(fields[1], 64)
	l15, _ := strconv.ParseFloat(fields[2], 64)
	return l1, l5, l15
}

func (hc *HostCollector) readMemInfo() (total, used, avail uint64, pct float64) {
	b, err := os.ReadFile(filepath.Join(hc.opts.ProcRoot, "meminfo"))
	if err != nil {
		return 0, 0, 0, 0
	}
	var memTotalKB, memAvailKB, memFreeKB, buffersKB, cachedKB uint64
	var hasAvail bool

	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			memTotalKB = val
		case "MemAvailable:":
			memAvailKB = val
			hasAvail = true
		case "MemFree:":
			memFreeKB = val
		case "Buffers:":
			buffersKB = val
		case "Cached:":
			cachedKB = val
		}
	}

	if memTotalKB == 0 {
		return 0, 0, 0, 0
	}
	if !hasAvail {
		memAvailKB = memFreeKB + buffersKB + cachedKB
	}
	if memAvailKB > memTotalKB {
		memAvailKB = memTotalKB
	}
	total = memTotalKB * 1024
	avail = memAvailKB * 1024
	used = total - avail
	pct = round1((float64(used) / float64(total)) * 100.0)
	return total, used, avail, pct
}

func (hc *HostCollector) readCPUTicks() (busy, total uint64, ok bool) {
	b, err := os.ReadFile(filepath.Join(hc.opts.ProcRoot, "stat"))
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return 0, 0, false
		}
		var vals [8]uint64
		for i := 0; i < len(vals) && i+1 < len(fields); i++ {
			v, err := strconv.ParseUint(fields[i+1], 10, 64)
			if err != nil {
				return 0, 0, false
			}
			vals[i] = v
			total += v
		}
		idleAll := vals[3] + vals[4]
		if total >= idleAll {
			busy = total - idleAll
		}
		return busy, total, total > 0
	}
	return 0, 0, false
}

func (hc *HostCollector) sampleCPUPercent() float64 {
	busy, total, ok := hc.readCPUTicks()
	if !ok {
		return 0
	}
	hc.mu.Lock()
	defer hc.mu.Unlock()

	var pct float64
	if hc.hasPrevCPU && total > hc.prevCPUTot && busy >= hc.prevCPUBusy {
		dTot := total - hc.prevCPUTot
		dBusy := busy - hc.prevCPUBusy
		pct = round1(math.Min(100.0, (float64(dBusy)/float64(dTot))*100.0))
	}
	hc.prevCPUBusy = busy
	hc.prevCPUTot = total
	hc.hasPrevCPU = true
	return pct
}

func (hc *HostCollector) readCPUTemp() *float64 {
	hwmonDirs, _ := filepath.Glob(filepath.Join(hc.opts.SysRoot, "class", "hwmon", "hwmon*"))
	sort.Strings(hwmonDirs)
	for _, dir := range hwmonDirs {
		name := readTrimmed(filepath.Join(dir, "name"))
		switch name {
		case "coretemp", "k10temp", "zenpower", "cpu_thermal":
			if t := readHwmonPackageTemp(dir); t != nil {
				return t
			}
		}
	}

	tzDirs, _ := filepath.Glob(filepath.Join(hc.opts.SysRoot, "class", "thermal", "thermal_zone*"))
	sort.Strings(tzDirs)
	for _, dir := range tzDirs {
		typ := readTrimmed(filepath.Join(dir, "type"))
		if typ == "x86_pkg_temp" || typ == "cpu-thermal" {
			if milli, ok := readInt(filepath.Join(dir, "temp")); ok {
				v := round1(float64(milli) / 1000.0)
				return &v
			}
		}
	}
	return nil
}

func readHwmonPackageTemp(dir string) *float64 {
	labels, _ := filepath.Glob(filepath.Join(dir, "temp*_label"))
	sort.Strings(labels)
	for _, lpath := range labels {
		lbl := readTrimmed(lpath)
		if strings.HasPrefix(lbl, "Package id") || lbl == "Tctl" || lbl == "Tdie" {
			inPath := strings.TrimSuffix(lpath, "_label") + "_input"
			if milli, ok := readInt(inPath); ok {
				v := round1(float64(milli) / 1000.0)
				return &v
			}
		}
	}
	if milli, ok := readInt(filepath.Join(dir, "temp1_input")); ok {
		v := round1(float64(milli) / 1000.0)
		return &v
	}
	return nil
}

func (hc *HostCollector) readFanRPM() *int {
	hwmonDirs, _ := filepath.Glob(filepath.Join(hc.opts.SysRoot, "class", "hwmon", "hwmon*"))
	sort.Strings(hwmonDirs)

	// Prefer dell_smm or thinkpad_hwmon first if present, then any hwmon exposing fan*_input.
	var fallback *int
	for _, dir := range hwmonDirs {
		name := readTrimmed(filepath.Join(dir, "name"))
		inputs, _ := filepath.Glob(filepath.Join(dir, "fan*_input"))
		sort.Strings(inputs)
		for _, inPath := range inputs {
			rpm, ok := readInt(inPath)
			if !ok || rpm < 0 {
				continue
			}
			val := rpm
			if name == "dell_smm" || name == "thinkpad" {
				return &val
			}
			if fallback == nil {
				fallback = &val
			}
		}
	}
	return fallback
}

func (hc *HostCollector) readPower() *PowerMetrics {
	psRoot := filepath.Join(hc.opts.SysRoot, "class", "power_supply")
	batDirs, _ := filepath.Glob(filepath.Join(psRoot, "BAT*"))
	sort.Strings(batDirs)
	if len(batDirs) == 0 {
		return nil
	}

	batDir := batDirs[0]
	capVal, ok := readInt(filepath.Join(batDir, "capacity"))
	if !ok {
		capVal = 0
	}
	if capVal > 100 {
		capVal = 100
	}
	status := readTrimmed(filepath.Join(batDir, "status"))
	if status == "" {
		status = "Unknown"
	}

	acOnline := status != "Discharging"
	if entries, err := os.ReadDir(psRoot); err == nil {
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasPrefix(name, "BAT") {
				continue
			}
			dir := filepath.Join(psRoot, name)
			typ := readTrimmed(filepath.Join(dir, "type"))
			if name == "AC" || name == "ACAD" || strings.HasPrefix(name, "ADP") || typ == "Mains" {
				if online, ok := readInt(filepath.Join(dir, "online")); ok {
					acOnline = online == 1
					break
				}
			}
		}
	}

	return &PowerMetrics{
		ACOnline:       acOnline,
		OnBattery:      !acOnline,
		BatteryPercent: capVal,
		BatteryStatus:  status,
	}
}

func (hc *HostCollector) sampleNetwork() NetworkMetrics {
	hc.mu.Lock()
	primaryIface := hc.opts.PrimaryIface
	vpnIface := hc.opts.VPNIface
	hc.mu.Unlock()

	now := hc.now()
	devMap := hc.readNetDev()
	wirelessMap := hc.readWireless()

	var nm NetworkMetrics
	if primaryIface != "" {
		nm.Primary = hc.buildIfaceMetrics(primaryIface, now, devMap, wirelessMap)
	}
	if vpnIface != "" {
		nm.VPN = hc.buildIfaceMetrics(vpnIface, now, devMap, wirelessMap)
	}
	return nm
}

func (hc *HostCollector) buildIfaceMetrics(name string, now time.Time, devMap map[string][2]uint64, wirelessMap map[string][2]int) *IfaceMetrics {
	im := &IfaceMetrics{
		Name: name,
		Up:   hc.readIfaceUp(name),
	}

	if counts, ok := devMap[name]; ok {
		hc.mu.Lock()
		prev, hasPrev := hc.prevNet[name]
		if hasPrev {
			dt := now.Sub(prev.at).Seconds()
			if dt > 0 {
				if counts[0] >= prev.rxBytes {
					im.RxBytesPerSec = round1(float64(counts[0]-prev.rxBytes) / dt)
				}
				if counts[1] >= prev.txBytes {
					im.TxBytesPerSec = round1(float64(counts[1]-prev.txBytes) / dt)
				}
			}
		}
		hc.prevNet[name] = netCounter{rxBytes: counts[0], txBytes: counts[1], at: now}
		hc.mu.Unlock()
	}

	if w, ok := wirelessMap[name]; ok {
		qual := w[0]
		dbm := w[1]
		im.WifiDBM = &dbm
		im.WifiQualityPct = &qual
	}

	return im
}

func (hc *HostCollector) readIfaceUp(name string) bool {
	netDir := filepath.Join(hc.opts.SysRoot, "class", "net", name)
	oper := readTrimmed(filepath.Join(netDir, "operstate"))
	carrier := readTrimmed(filepath.Join(netDir, "carrier"))
	// Linux TUN devices (e.g. tailscale0) report operstate="unknown" with carrier="1" when active.
	return (oper == "up" || oper == "unknown") && carrier == "1"
}

func (hc *HostCollector) readNetDev() map[string][2]uint64 {
	p := filepath.Join(hc.opts.ProcRoot, "1", "net", "dev")
	b, err := os.ReadFile(p)
	if err != nil {
		b, err = os.ReadFile(filepath.Join(hc.opts.ProcRoot, "net", "dev"))
		if err != nil {
			return nil
		}
	}
	out := make(map[string][2]uint64)
	for _, line := range strings.Split(string(b), "\n") {
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		iface := strings.TrimSpace(line[:colon])
		fields := strings.Fields(line[colon+1:])
		if len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 == nil && err2 == nil {
			out[iface] = [2]uint64{rx, tx}
		}
	}
	return out
}

func (hc *HostCollector) readWireless() map[string][2]int {
	p := filepath.Join(hc.opts.ProcRoot, "1", "net", "wireless")
	b, err := os.ReadFile(p)
	if err != nil {
		b, err = os.ReadFile(filepath.Join(hc.opts.ProcRoot, "net", "wireless"))
		if err != nil {
			return nil
		}
	}
	out := make(map[string][2]int)
	for _, line := range strings.Split(string(b), "\n") {
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		iface := strings.TrimSpace(line[:colon])
		fields := strings.Fields(line[colon+1:])
		if len(fields) < 3 {
			continue
		}
		linkRaw := strings.TrimSuffix(fields[1], ".")
		lvlRaw := strings.TrimSuffix(fields[2], ".")
		linkVal, err1 := strconv.ParseFloat(linkRaw, 64)
		lvlVal, err2 := strconv.ParseFloat(lvlRaw, 64)
		if err1 == nil && err2 == nil {
			qualPct := int(math.Round((linkVal / 70.0) * 100.0))
			if qualPct < 0 {
				qualPct = 0
			} else if qualPct > 100 {
				qualPct = 100
			}
			out[iface] = [2]int{qualPct, int(math.Round(lvlVal))}
		}
	}
	return out
}

func readTrimmed(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(p string) (int, bool) {
	s := readTrimmed(p)
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
