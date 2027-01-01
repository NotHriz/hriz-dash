package collector

import (
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func writeFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestHostCollectorFullLaptopMetrics(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")

	writeFixture(t, hostRoot, "etc/hostname", "nas-alpha\n")
	writeFixture(t, hostRoot, "etc/os-release", "NAME=\"Ubuntu\"\nPRETTY_NAME=\"Ubuntu 26.04.1 LTS\"\nVERSION_ID=\"26.04\"\n")

	writeFixture(t, procRoot, "uptime", "1231200.45 4500000.12\n")
	writeFixture(t, procRoot, "loadavg", "0.42 0.38 0.31 1/320 12345\n")
	writeFixture(t, procRoot, "meminfo",
		"MemTotal:        7340032 kB\n"+
			"MemFree:         1048576 kB\n"+
			"MemAvailable:    3774873 kB\n"+
			"Buffers:          262144 kB\n"+
			"Cached:          2464153 kB\n")
	// Initial CPU sample: total = 1000, idle+iowait = 800
	writeFixture(t, procRoot, "stat", "cpu  120 10 60 790 10 5 5 0 0 0\ncpu0 60 5 30 395 5 2 3 0 0 0\n")

	writeFixture(t, procRoot, "1/net/dev",
		"Inter-|   Receive                                                |  Transmit\n"+
			" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n"+
			"    lo:    1000      10    0    0    0     0          0         0     1000      10    0    0    0     0       0          0\n"+
			"wlp3s0: 1000000    1000    0    0    0     0          0         0   500000     500    0    0    0     0       0          0\n"+
			"tailscale0: 200000  200    0    0    0     0          0         0   100000     100    0    0    0     0       0          0\n")
	writeFixture(t, procRoot, "1/net/wireless",
		"Inter-| sta-|   Quality        |   Discarded packets               | Missed | WE\n"+
			" face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22\n"+
			"wlp3s0: 0000   56.  -54.  -256        0      0      0      5      0        0\n")

	// Non-CPU hwmon index first to ensure scanning by name rather than hard-coded hwmon index.
	writeFixture(t, sysRoot, "class/hwmon/hwmon1/name", "acpitz\n")
	writeFixture(t, sysRoot, "class/hwmon/hwmon1/temp1_input", "27800\n")

	// Dell SMM fan reporting 0 RPM while idle (must NOT be nil).
	writeFixture(t, sysRoot, "class/hwmon/hwmon4/name", "dell_smm\n")
	writeFixture(t, sysRoot, "class/hwmon/hwmon4/fan1_input", "0\n")

	// Coretemp package sensor at hwmon6 temp2 (not temp1) to test label matching.
	writeFixture(t, sysRoot, "class/hwmon/hwmon6/name", "coretemp\n")
	writeFixture(t, sysRoot, "class/hwmon/hwmon6/temp1_label", "Core 0\n")
	writeFixture(t, sysRoot, "class/hwmon/hwmon6/temp1_input", "49000\n")
	writeFixture(t, sysRoot, "class/hwmon/hwmon6/temp2_label", "Package id 0\n")
	writeFixture(t, sysRoot, "class/hwmon/hwmon6/temp2_input", "54000\n")

	// Power supply: AC online + BAT0 100% Charging
	writeFixture(t, sysRoot, "class/power_supply/AC/type", "Mains\n")
	writeFixture(t, sysRoot, "class/power_supply/AC/online", "1\n")
	writeFixture(t, sysRoot, "class/power_supply/BAT0/type", "Battery\n")
	writeFixture(t, sysRoot, "class/power_supply/BAT0/capacity", "100\n")
	writeFixture(t, sysRoot, "class/power_supply/BAT0/status", "Charging\n")

	// Network interfaces: wlp3s0 operstate=up, tailscale0 operstate=unknown + carrier=1
	writeFixture(t, sysRoot, "class/net/wlp3s0/operstate", "up\n")
	writeFixture(t, sysRoot, "class/net/wlp3s0/carrier", "1\n")
	writeFixture(t, sysRoot, "class/net/tailscale0/operstate", "unknown\n")
	writeFixture(t, sysRoot, "class/net/tailscale0/carrier", "1\n")

	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	hc := NewHostCollector(HostOptions{
		ProcRoot:     procRoot,
		SysRoot:      sysRoot,
		HostRoot:     hostRoot,
		PrimaryIface: "wlp3s0",
		VPNIface:     "tailscale0",
		Now:          func() time.Time { return now },
	})

	// Advance 2 seconds: total +400 (1000 -> 1400), idle+iowait +300 (800 -> 1100) => busy +100 / 400 = 25.0%
	now = now.Add(2 * time.Second)
	writeFixture(t, procRoot, "stat", "cpu  190 10 90 1085 15 5 5 0 0 0\n")
	// wlp3s0 RX +8,000,000 bytes (4,000,000 B/s), TX +1,600,000 bytes (800,000 B/s)
	writeFixture(t, procRoot, "1/net/dev",
		"Inter-|   Receive |  Transmit\n"+
			" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n"+
			"wlp3s0: 9000000 2000 0 0 0 0 0 0 2100000 1000 0 0 0 0 0 0\n"+
			"tailscale0: 220000 210 0 0 0 0 0 0 110000 105 0 0 0 0 0 0\n")

	m := hc.Collect()

	if m.Hostname != "nas-alpha" {
		t.Errorf("Hostname = %q, want nas-alpha", m.Hostname)
	}
	if m.OS != "Ubuntu 26.04.1 LTS" {
		t.Errorf("OS = %q, want Ubuntu 26.04.1 LTS", m.OS)
	}
	if m.UptimeSeconds != 1231200 {
		t.Errorf("UptimeSeconds = %d, want 1231200", m.UptimeSeconds)
	}
	if math.Abs(m.CPUPercent-25.0) > 0.01 {
		t.Errorf("CPUPercent = %.2f, want 25.00", m.CPUPercent)
	}
	if math.Abs(m.Load1-0.42) > 0.001 || math.Abs(m.Load5-0.38) > 0.001 || math.Abs(m.Load15-0.31) > 0.001 {
		t.Errorf("Load = (%.2f, %.2f, %.2f), want (0.42, 0.38, 0.31)", m.Load1, m.Load5, m.Load15)
	}
	if m.MemTotalBytes != 7340032*1024 {
		t.Errorf("MemTotalBytes = %d", m.MemTotalBytes)
	}
	if m.CPUTempC == nil || math.Abs(*m.CPUTempC-54.0) > 0.01 {
		t.Fatalf("CPUTempC = %v, want 54.0", m.CPUTempC)
	}
	if m.FanRPM == nil {
		t.Fatalf("FanRPM = nil, want non-nil pointer to 0")
	}
	if *m.FanRPM != 0 {
		t.Errorf("*FanRPM = %d, want 0", *m.FanRPM)
	}
	if m.Power == nil {
		t.Fatalf("Power = nil, want non-nil")
	}
	if !m.Power.ACOnline || m.Power.OnBattery || m.Power.BatteryPercent != 100 || m.Power.BatteryStatus != "Charging" {
		t.Errorf("unexpected Power: %+v", m.Power)
	}
	if m.Network.Primary == nil || !m.Network.Primary.Up {
		t.Fatalf("Primary iface expected Up, got %+v", m.Network.Primary)
	}
	if math.Abs(m.Network.Primary.RxBytesPerSec-4000000) > 1 || math.Abs(m.Network.Primary.TxBytesPerSec-800000) > 1 {
		t.Errorf("Primary rates = (%.0f, %.0f), want (4000000, 800000)", m.Network.Primary.RxBytesPerSec, m.Network.Primary.TxBytesPerSec)
	}
	if m.Network.Primary.WifiDBM == nil || *m.Network.Primary.WifiDBM != -54 {
		t.Errorf("WifiDBM = %v, want -54", m.Network.Primary.WifiDBM)
	}
	if m.Network.VPN == nil || !m.Network.VPN.Up {
		t.Fatalf("VPN tailscale0 (operstate=unknown, carrier=1) expected Up=true, got %+v", m.Network.VPN)
	}
}

func TestHostCollectorBatteryOutageAndThermalFallback(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")

	writeFixture(t, hostRoot, "etc/hostname", "raw-host\n")
	writeFixture(t, procRoot, "uptime", "600.0 1000.0\n")
	writeFixture(t, procRoot, "loadavg", "1.20 0.80 0.50 2/100 999\n")
	writeFixture(t, procRoot, "meminfo", "MemTotal: 4000000 kB\nMemAvailable: 2000000 kB\n")
	writeFixture(t, procRoot, "stat", "cpu  100 0 50 850 0 0 0 0 0 0\n")

	// Fallback thermal_zone x86_pkg_temp (no coretemp hwmon)
	writeFixture(t, sysRoot, "class/thermal/thermal_zone0/type", "acpitz\n")
	writeFixture(t, sysRoot, "class/thermal/thermal_zone0/temp", "25000\n")
	writeFixture(t, sysRoot, "class/thermal/thermal_zone2/type", "x86_pkg_temp\n")
	writeFixture(t, sysRoot, "class/thermal/thermal_zone2/temp", "68500\n")

	// Power outage: AC unplugged (online = 0), running on battery 82%
	writeFixture(t, sysRoot, "class/power_supply/AC/type", "Mains\n")
	writeFixture(t, sysRoot, "class/power_supply/AC/online", "0\n")
	writeFixture(t, sysRoot, "class/power_supply/BAT0/capacity", "82\n")
	writeFixture(t, sysRoot, "class/power_supply/BAT0/status", "Discharging\n")

	// VPN interface down (carrier = 0)
	writeFixture(t, sysRoot, "class/net/tailscale0/operstate", "down\n")
	writeFixture(t, sysRoot, "class/net/tailscale0/carrier", "0\n")

	hc := NewHostCollector(HostOptions{
		ProcRoot:    procRoot,
		SysRoot:     sysRoot,
		HostRoot:    hostRoot,
		DisplayName: "custom-display",
		VPNIface:    "tailscale0",
	})
	m := hc.Collect()

	if m.Hostname != "custom-display" {
		t.Errorf("DisplayName override failed: got %q", m.Hostname)
	}
	if m.CPUTempC == nil || math.Abs(*m.CPUTempC-68.5) > 0.01 {
		t.Fatalf("thermal_zone fallback failed: got %v, want 68.5", m.CPUTempC)
	}
	if m.FanRPM != nil {
		t.Errorf("expected FanRPM = nil when no fan sensor exists, got %d", *m.FanRPM)
	}
	if m.Power == nil || m.Power.ACOnline || !m.Power.OnBattery || m.Power.BatteryPercent != 82 {
		t.Fatalf("expected OnBattery=true, ACOnline=false, BatteryPercent=82, got %+v", m.Power)
	}
	if m.Network.VPN == nil || m.Network.VPN.Up {
		t.Errorf("expected VPN Up=false when carrier=0, got %+v", m.Network.VPN)
	}
}

func TestHostCollectorDesktopWithoutSensors(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")

	writeFixture(t, hostRoot, "etc/hostname", "desktop-vm\n")
	if err := os.MkdirAll(sysRoot, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", sysRoot, err)
	}
	writeFixture(t, procRoot, "uptime", "120.0 200.0\n")
	writeFixture(t, procRoot, "loadavg", "0.05 0.05 0.05 1/50 100\n")
	writeFixture(t, procRoot, "meminfo", "MemTotal: 8000000 kB\nMemAvailable: 6000000 kB\n")
	writeFixture(t, procRoot, "stat", "cpu  10 0 10 980 0 0 0 0 0 0\n")

	hc := NewHostCollector(HostOptions{
		ProcRoot: procRoot,
		SysRoot:  sysRoot,
		HostRoot: hostRoot,
	})
	m := hc.Collect()

	if m.CPUTempC != nil {
		t.Errorf("expected nil CPUTempC on sensorless VM, got %v", *m.CPUTempC)
	}
	if m.FanRPM != nil {
		t.Errorf("expected nil FanRPM on sensorless VM, got %v", *m.FanRPM)
	}
	if m.Power != nil {
		t.Errorf("expected nil Power on desktop without BAT*, got %+v", m.Power)
	}
}

func TestHostCollectorUpdateConfigPreservesDeltasAndRaceSafe(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")

	writeFixture(t, hostRoot, "etc/hostname", "fallback-host\n")
	writeFixture(t, procRoot, "uptime", "600.0 1000.0\n")
	writeFixture(t, procRoot, "loadavg", "0.10 0.10 0.10 1/50 100\n")
	writeFixture(t, procRoot, "meminfo", "MemTotal: 4000000 kB\nMemAvailable: 2000000 kB\n")
	// Initial CPU: total=1000, idle=800, busy=200
	writeFixture(t, procRoot, "stat", "cpu  120 10 60 790 10 5 5 0 0 0\n")
	writeFixture(t, procRoot, "1/net/dev",
		"Inter-|   Receive |  Transmit\n"+
			" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n"+
			"eth0: 1000 10 0 0 0 0 0 0 500 5 0 0 0 0 0 0\n"+
			"eth1: 2000 20 0 0 0 0 0 0 1000 10 0 0 0 0 0 0\n"+
			"wg0: 5000 50 0 0 0 0 0 0 2500 25 0 0 0 0 0 0\n")
	writeFixture(t, sysRoot, "class/net/eth0/operstate", "up\n")
	writeFixture(t, sysRoot, "class/net/eth0/carrier", "1\n")
	writeFixture(t, sysRoot, "class/net/eth1/operstate", "up\n")
	writeFixture(t, sysRoot, "class/net/eth1/carrier", "1\n")
	writeFixture(t, sysRoot, "class/net/wg0/operstate", "unknown\n")
	writeFixture(t, sysRoot, "class/net/wg0/carrier", "1\n")

	var nowMu sync.Mutex
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	hc := NewHostCollector(HostOptions{
		ProcRoot:     procRoot,
		SysRoot:      sysRoot,
		HostRoot:     hostRoot,
		DisplayName:  "old-name",
		PrimaryIface: "eth0",
		VPNIface:     "wg0",
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})

	// Swap DisplayName and PrimaryIface (eth0 -> eth1), keep VPNIface (wg0).
	hc.UpdateConfig("  new-name  ", "eth1", "wg0")

	// Verify removed interface eth0 was pruned while wg0 remained cached.
	hc.mu.Lock()
	_, hasEth0 := hc.prevNet["eth0"]
	_, hasWG0 := hc.prevNet["wg0"]
	hc.mu.Unlock()
	if hasEth0 {
		t.Error("expected removed interface eth0 to be pruned from prevNet")
	}
	if !hasWG0 {
		t.Error("expected unchanged interface wg0 to remain in prevNet")
	}

	// Advance 2s: CPU delta +400 total, +100 busy => 25.0%; wg0 RX +2000 B => 1000 B/s.
	nowMu.Lock()
	now = now.Add(2 * time.Second)
	nowMu.Unlock()
	writeFixture(t, procRoot, "stat", "cpu  190 10 90 1085 15 5 5 0 0 0\n")
	writeFixture(t, procRoot, "1/net/dev",
		"Inter-|   Receive |  Transmit\n"+
			" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n"+
			"eth0: 5000 50 0 0 0 0 0 0 2500 25 0 0 0 0 0 0\n"+
			"eth1: 4000 40 0 0 0 0 0 0 2000 20 0 0 0 0 0 0\n"+
			"wg0: 7000 70 0 0 0 0 0 0 3500 35 0 0 0 0 0 0\n")

	m := hc.Collect()
	if m.Hostname != "new-name" {
		t.Errorf("Hostname = %q, want new-name", m.Hostname)
	}
	if math.Abs(m.CPUPercent-25.0) > 0.01 {
		t.Errorf("CPUPercent = %.2f, want 25.0 (CPU delta should be preserved across UpdateConfig)", m.CPUPercent)
	}
	if m.Network.Primary == nil || m.Network.Primary.Name != "eth1" {
		t.Fatalf("Primary = %+v, want eth1", m.Network.Primary)
	}
	if m.Network.VPN == nil || m.Network.VPN.Name != "wg0" {
		t.Fatalf("VPN = %+v, want wg0", m.Network.VPN)
	}
	if math.Abs(m.Network.VPN.RxBytesPerSec-1000.0) > 0.5 {
		t.Errorf("VPN RxBytesPerSec = %.1f, want 1000.0 (unchanged interface delta should be preserved)", m.Network.VPN.RxBytesPerSec)
	}

	// Clearing DisplayName falls back to /etc/hostname.
	hc.UpdateConfig("", "", "")
	m2 := hc.Collect()
	if m2.Hostname != "fallback-host" {
		t.Errorf("Hostname after clearing DisplayName = %q, want fallback-host", m2.Hostname)
	}
	if m2.Network.Primary != nil || m2.Network.VPN != nil {
		t.Errorf("expected nil Primary/VPN after clearing interfaces, got %+v", m2.Network)
	}

	// Concurrent UpdateConfig + Collect stress test for -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if j%2 == 0 {
					hc.UpdateConfig("host-a", "eth0", "wg0")
				} else {
					hc.UpdateConfig("", "eth1", "")
				}
				_ = hc.Collect()
			}
		}(i)
	}
	wg.Wait()
}
