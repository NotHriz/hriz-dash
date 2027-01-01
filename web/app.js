(function () {
  "use strict";

  const el = (id) => document.getElementById(id);

  const MAX_LOG_LINES = 2000;

  const state = {
    snap: null,
    authenticated: false,
    readOnly: true,
    reloadingConfig: false,
    pendingActions: new Set(),
    confirmTarget: null,
    toastTimer: null,
    es: null,
  };

  const logsState = {
    container: null,
    triggerEl: null,
    controller: null,
    lines: [],
    pausedQueue: [],
    connected: false,
    paused: false,
    ended: false,
    errored: false,
    showTs: false,
    wrap: false,
    autoScroll: true,
    filter: "",
    tail: 250,
  };

  function fmtBytes(bytes, useSI) {
    if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
    const base = useSI ? 1000 : 1024;
    const units = useSI ? ["B", "KB", "MB", "GB", "TB"] : ["B", "KiB", "MiB", "GiB", "TiB"];
    let val = bytes;
    let i = 0;
    while (val >= base && i < units.length - 1) {
      val /= base;
      i++;
    }
    const digits = val >= 100 || i === 0 ? 0 : 1;
    return val.toFixed(digits) + " " + units[i];
  }

  function fmtMemShort(bytes) {
    if (!Number.isFinite(bytes) || bytes <= 0) return "0M";
    const mib = bytes / (1024 * 1024);
    if (mib >= 1024) return (mib / 1024).toFixed(2) + "G";
    return Math.round(mib) + "M";
  }

  function fmtRate(bytesPerSec) {
    if (!Number.isFinite(bytesPerSec) || bytesPerSec <= 0) return "0.0";
    const mb = bytesPerSec / (1000 * 1000);
    if (mb >= 0.1) return mb.toFixed(1) + "M/s";
    return Math.round(bytesPerSec / 1000) + "K/s";
  }

  function fmtUptime(sec) {
    if (!Number.isFinite(sec) || sec <= 0) return "0m";
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    if (d > 0) return d + "d " + String(h).padStart(2, "0") + "h";
    if (h > 0) return h + "h " + String(m).padStart(2, "0") + "m";
    return m + "m";
  }

  function setBar(barEl, pct, mode) {
    const clamped = Math.max(0, Math.min(100, Number(pct) || 0));
    barEl.style.width = clamped.toFixed(1) + "%";
    barEl.classList.remove("fill-warn", "fill-danger");
    if (mode === "signal") {
      if (clamped < 25) barEl.classList.add("fill-danger");
      else if (clamped < 45) barEl.classList.add("fill-warn");
    } else if (mode !== "plain") {
      if (clamped >= 90) barEl.classList.add("fill-danger");
      else if (clamped >= 75) barEl.classList.add("fill-warn");
    }
  }

  function showToast(msg, variant) {
    const t = el("toast");
    const isError = variant === true || variant === "error";
    const isWarn = variant === "warn";
    t.textContent = msg;
    t.classList.toggle("toast-error", isError);
    t.classList.toggle("toast-warn", isWarn);
    t.hidden = false;
    if (typeof t.showPopover === "function") {
      try {
        t.showPopover();
      } catch (_) {
        // Ignore if already open or unsupported in current context.
      }
    }
    clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => {
      if (typeof t.hidePopover === "function") {
        try {
          t.hidePopover();
        } catch (_) {
          // Ignore if already closed.
        }
      }
      t.hidden = true;
    }, 3200);
  }

  function setStreamState(kind, label) {
    const pill = el("stream-pill");
    pill.className = "pill pill-" + kind;
    el("stream-text").textContent = label;
  }

  function updateAuthButton() {
    const btn = el("auth-btn");
    const reloadBtn = el("reload-cfg-btn");
    if (reloadBtn) {
      reloadBtn.hidden = state.readOnly || !state.authenticated;
      reloadBtn.disabled = state.reloadingConfig;
      reloadBtn.textContent = state.reloadingConfig ? "Reloading..." : "Reload Config";
    }
    if (state.readOnly) {
      btn.hidden = true;
      return;
    }
    btn.hidden = false;
    if (state.authenticated) {
      btn.textContent = "Lock Controls";
      btn.classList.add("btn-unlocked");
    } else {
      btn.textContent = "Unlock Controls";
      btn.classList.remove("btn-unlocked");
    }
  }

  function resolveServiceHref(svc) {
    if (svc.url) return svc.url;
    if (svc.port > 0) {
      return "http://" + window.location.hostname + ":" + svc.port;
    }
    return null;
  }

  function resolveServiceTag(svc) {
    if (svc.tag) return svc.tag;
    if (svc.url) {
      try {
        return new URL(svc.url).host;
      } catch (_) {
        return svc.url;
      }
    }
    if (svc.port > 0) return ":" + svc.port;
    return "Internal";
  }

  function renderHeaderAndAlerts(snap) {
    const host = snap.host || {};
    const name = host.hostname || "Server";
    document.title = name + " — Dashboard";
    el("host-name").textContent = name;
    el("host-meta").textContent = [
      window.location.host,
      host.os || "Linux",
      "Up " + fmtUptime(host.uptime_seconds),
    ].join(" · ");

    const alerts = [];
    const mounts = snap.mounts || [];
    for (const m of mounts) {
      if (m.require_mount && !m.mounted) {
        alerts.push("Storage alert: " + m.name + " (" + m.path + ") is UNMOUNTED");
      }
    }
    if (host.power && host.power.on_battery) {
      alerts.push("Power alert: Running on battery (" + host.power.battery_percent + "%) — AC adapter disconnected");
    }
    const banner = el("alert-banner");
    if (alerts.length > 0) {
      banner.textContent = alerts.join(" · ");
      banner.hidden = false;
    } else {
      banner.hidden = true;
    }

    const cfgBanner = el("config-banner");
    if (snap.config_error) {
      cfgBanner.textContent = snap.config_error;
      cfgBanner.hidden = false;
    } else {
      cfgBanner.hidden = true;
    }

    const db = el("docker-banner");
    if (snap.docker_error) {
      db.textContent = "Docker telemetry degraded: " + snap.docker_error;
      db.hidden = false;
    } else {
      db.hidden = true;
    }
  }

  function renderCPUCard(host) {
    const cpuPct = Number(host.cpu_percent) || 0;
    const cpuParts = [cpuPct.toFixed(0) + "%"];
    if (host.cpu_temp_c !== null && host.cpu_temp_c !== undefined) {
      cpuParts.push(Math.round(host.cpu_temp_c) + "°C");
    }
    el("val-cpu").textContent = cpuParts.join(" · ");

    const cpuSub = ["Load " + (Number(host.load_1) || 0).toFixed(2)];
    if (host.fan_rpm !== null && host.fan_rpm !== undefined) {
      cpuSub.push("Fan " + Number(host.fan_rpm).toLocaleString() + " RPM");
    }
    el("sub-cpu").textContent = cpuSub.join(" · ");
    setBar(el("bar-cpu"), cpuPct);
  }

  function renderMemCard(host) {
    const memTotal = host.mem_total_bytes || 0;
    const memUsed = host.mem_used_bytes || 0;
    const memAvail = host.mem_avail_bytes || 0;
    const memPct = Number(host.mem_used_percent) || 0;
    el("val-mem").textContent = fmtBytes(memUsed, false) + " / " + fmtBytes(memTotal, false);
    el("sub-mem").textContent = memPct.toFixed(0) + "% used · " + fmtBytes(memAvail, false) + " free";
    setBar(el("bar-mem"), memPct);
  }

  function setStorageAlert(path, headline, detail, badgeText) {
    el("lbl-storage").textContent = "Storage (" + path + ")";
    el("val-storage").textContent = headline;
    el("sub-storage").textContent = detail;
    el("card-storage").classList.add("state-danger");
    el("badge-storage").textContent = badgeText;
    el("badge-storage").hidden = false;
    setBar(el("bar-storage"), 100);
    el("bar-storage").classList.add("fill-danger");
  }

  function renderStorageCard(mounts) {
    const cardStorage = el("card-storage");
    const badgeStorage = el("badge-storage");
    if (mounts.length === 0) {
      el("lbl-storage").textContent = "Storage";
      el("val-storage").textContent = "None configured";
      el("sub-storage").textContent = "Add [[mounts]] in config.toml";
      setBar(el("bar-storage"), 0);
      cardStorage.classList.remove("state-danger");
      badgeStorage.hidden = true;
      return;
    }

    const unmounted = mounts.find((m) => m.require_mount && !m.mounted);
    if (unmounted) {
      setStorageAlert(unmounted.path, "UNMOUNTED", unmounted.error || (unmounted.name + " disconnected"), "UNMOUNTED");
      return;
    }

    const primaryMount = mounts.find((m) => m.require_mount) || mounts[0];
    if (!primaryMount.mounted) {
      setStorageAlert(primaryMount.path, "OFFLINE", primaryMount.error || (primaryMount.name + " unavailable"), "OFFLINE");
      return;
    }

    cardStorage.classList.remove("state-danger");
    badgeStorage.textContent = "UNMOUNTED";
    badgeStorage.hidden = true;
    el("lbl-storage").textContent = "Storage";
    el("val-storage").textContent = primaryMount.used_percent.toFixed(0) + "% · " + fmtBytes(primaryMount.free_bytes, true) + " free";
    el("sub-storage").textContent = mounts.map((m) => {
      const label = m.path === "/" ? "/" : m.name;
      if (!m.mounted) return label + " Offline";
      return label + " " + m.used_percent.toFixed(0) + "% (" + fmtBytes(m.free_bytes, true).replace(" ", "") + ")";
    }).join(" · ");
    setBar(el("bar-storage"), primaryMount.used_percent);
  }

  function renderNetworkCard(host) {
    const cardNet = el("card-net");
    const badgePower = el("badge-power");
    const net = host.network || {};
    const pwr = host.power;
    const topParts = [];

    cardNet.classList.remove("state-warn", "state-danger");
    badgePower.hidden = true;

    if (pwr) {
      if (pwr.on_battery) {
        const critical = pwr.battery_percent <= 25;
        topParts.push("BAT " + pwr.battery_percent + "%");
        badgePower.hidden = false;
        badgePower.textContent = "ON BATTERY";
        badgePower.className = critical ? "badge badge-danger" : "badge badge-warn";
        cardNet.classList.add(critical ? "state-danger" : "state-warn");
      } else {
        topParts.push("AC " + pwr.battery_percent + "%");
      }
    }
    if (net.vpn) {
      topParts.push("VPN " + (net.vpn.up ? "Up" : "Down"));
    }
    if (topParts.length === 0 && net.primary) {
      topParts.push(net.primary.name + " " + (net.primary.up ? "Up" : "Down"));
    }
    el("lbl-net").textContent = pwr ? "Network & Power" : "Network";
    el("val-net").textContent = topParts.length > 0 ? topParts.join(" · ") : "No iface";

    const activeIface = net.primary || net.vpn;
    const subParts = [];
    if (activeIface) {
      subParts.push(
        activeIface.name +
        " ↓" + fmtRate(activeIface.rx_bytes_per_sec) +
        " ↑" + fmtRate(activeIface.tx_bytes_per_sec)
      );
      if (net.primary && net.primary.wifi_dbm !== undefined && net.primary.wifi_dbm !== null) {
        subParts.push(net.primary.wifi_dbm + " dBm");
      }
    }
    el("sub-net").textContent = subParts.length > 0 ? subParts.join(" · ") : "No network interfaces configured";

    let netBar = 0;
    let netMode = "signal";
    if (pwr && pwr.on_battery) {
      netBar = pwr.battery_percent;
      netMode = "plain";
    } else if (net.primary && net.primary.wifi_quality_pct !== undefined && net.primary.wifi_quality_pct !== null) {
      netBar = net.primary.wifi_quality_pct;
    } else if (pwr) {
      netBar = pwr.battery_percent;
    } else if (net.primary && net.primary.up) {
      netBar = 100;
      netMode = "plain";
    }
    setBar(el("bar-net"), netBar, netMode);
    if (pwr && pwr.on_battery) {
      el("bar-net").classList.add(pwr.battery_percent <= 25 ? "fill-danger" : "fill-warn");
    }
  }

  function renderTelemetry(snap) {
    const host = snap.host || {};
    renderCPUCard(host);
    renderMemCard(host);
    renderStorageCard(snap.mounts || []);
    renderNetworkCard(host);
  }

  function makeCard(item, isOther) {
    const card = document.createElement("article");
    card.className = "card";

    const stateStr = (item.state || "unknown").toLowerCase();
    const isRunning = stateStr === "running";
    const href = isOther ? null : resolveServiceHref(item);
    const tag = isOther ? (item.status || stateStr) : resolveServiceTag(item);

    const metricsParts = [];
    if (isRunning && item.stats_ok) {
      metricsParts.push((Number(item.cpu_percent) || 0).toFixed(1) + "%");
      metricsParts.push(fmtMemShort(item.mem_bytes));
    } else {
      metricsParts.push(stateStr);
    }

    const inner = document.createElement(href ? "a" : "div");
    if (href) {
      inner.className = "card-link";
      inner.href = href;
      inner.target = "_blank";
      inner.rel = "noopener noreferrer";
    } else {
      inner.className = "card-body";
    }

    const top = document.createElement("div");
    top.className = "c-top";
    const nameEl = document.createElement("span");
    nameEl.className = "c-name";
    nameEl.textContent = item.name;

    const stateWrap = document.createElement("span");
    stateWrap.className = "c-state";
    const dot = document.createElement("span");
    dot.className = "dot dot-" + stateStr;
    dot.setAttribute("role", "img");
    dot.setAttribute("aria-label", item.name + " status: " + stateStr);
    dot.title = stateStr + (item.status ? " — " + item.status : "");
    stateWrap.appendChild(dot);

    top.appendChild(nameEl);
    top.appendChild(stateWrap);

    const bot = document.createElement("div");
    bot.className = "c-bot mono";
    const tagEl = document.createElement("span");
    tagEl.className = "c-tag";
    tagEl.textContent = tag;
    tagEl.title = tag;

    const metricsEl = document.createElement("span");
    metricsEl.className = "c-metrics";
    metricsEl.textContent = metricsParts.join(" · ");

    bot.appendChild(tagEl);
    bot.appendChild(metricsEl);

    inner.appendChild(top);
    inner.appendChild(bot);
    card.appendChild(inner);

    const containerName = isOther ? item.name : item.container;
    const canViewLogs =
      state.authenticated &&
      !state.readOnly &&
      Boolean(containerName) &&
      stateStr !== "missing" &&
      stateStr !== "unknown" &&
      stateStr !== "unmapped";
    const canControl =
      canViewLogs &&
      !item.is_self &&
      (isOther || item.allow_actions !== false);

    if (canControl || canViewLogs) {
      const ctrls = document.createElement("div");
      ctrls.className = "c-controls";

      if (canControl) {
        const busy = state.pendingActions.has(containerName);
        if (isRunning) {
          const restartBtn = makeActionBtn("Restart", containerName, "restart", busy, false);
          const stopBtn = makeActionBtn("Stop", containerName, "stop", busy, true);
          ctrls.appendChild(restartBtn);
          ctrls.appendChild(stopBtn);
        } else {
          const startBtn = makeActionBtn("Start", containerName, "start", busy, false);
          ctrls.appendChild(startBtn);
        }
      }

      if (canViewLogs) {
        ctrls.appendChild(makeLogsBtn(containerName));
      }

      card.appendChild(ctrls);
    }

    return card;
  }

  function makeLogsBtn(containerName) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "act-btn";
    b.dataset.container = containerName;
    b.dataset.action = "logs";
    b.textContent = "Logs";
    b.addEventListener("click", () => {
      openLogsModal(containerName, b);
    });
    return b;
  }

  function makeActionBtn(label, containerName, action, busy, danger) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "act-btn" + (danger ? " act-btn-danger" : "");
    b.dataset.container = containerName;
    b.dataset.action = action;
    b.textContent = busy ? "Working..." : label;
    b.disabled = busy;
    b.addEventListener("click", () => {
      if (action === "start") {
        executeContainerAction(containerName, action);
      } else {
        openConfirmModal(containerName, action);
      }
    });
    return b;
  }

  function appendServiceSection(root, title, items, isOther) {
    if (items.length === 0) return;
    const sec = document.createElement("section");
    sec.className = "sec";
    const h = document.createElement("h2");
    h.className = "sec-h";
    h.textContent = title;
    sec.appendChild(h);

    const grid = document.createElement("div");
    grid.className = "grid";
    for (const item of items) {
      grid.appendChild(makeCard(item, isOther));
    }
    sec.appendChild(grid);
    root.appendChild(sec);
  }

  function renderServices(snap) {
    const root = el("services-root");
    const active = document.activeElement;
    let focusKey = null;
    if (active && root.contains(active)) {
      if (active.dataset && active.dataset.container && active.dataset.action) {
        focusKey = { kind: "btn", container: active.dataset.container, action: active.dataset.action };
      } else if (active.tagName === "A" && active.getAttribute("href")) {
        focusKey = { kind: "link", href: active.getAttribute("href") };
      }
    }
    root.textContent = "";

    const groups = snap.groups || [];
    const services = snap.services || [];
    for (const group of groups) {
      appendServiceSection(root, group, services.filter((s) => s.group === group), false);
    }
    appendServiceSection(root, "Other Containers", snap.other || [], true);

    if (focusKey) {
      let restore = null;
      if (focusKey.kind === "btn") {
        restore = Array.from(root.querySelectorAll("button.act-btn")).find(
          (b) => b.dataset.container === focusKey.container && b.dataset.action === focusKey.action
        );
      } else if (focusKey.kind === "link") {
        restore = Array.from(root.querySelectorAll("a.card-link")).find(
          (a) => a.getAttribute("href") === focusKey.href
        );
      }
      if (restore) restore.focus({ preventScroll: true });
    }
  }

  function render(snap) {
    state.snap = snap;
    state.readOnly = Boolean(snap.read_only);
    updateAuthButton();
    renderHeaderAndAlerts(snap);
    renderTelemetry(snap);
    renderServices(snap);
  }

  async function refreshAuth() {
    try {
      const resp = await fetch("/api/auth/me", { credentials: "same-origin" });
      if (resp.ok) {
        const data = await resp.json();
        state.authenticated = Boolean(data.authenticated);
        state.readOnly = Boolean(data.read_only);
        updateAuthButton();
        if (state.snap) renderServices(state.snap);
      }
    } catch (_) {
      // Ignore transient network errors; SSE keeps trying.
    }
  }

  function openLoginModal() {
    el("login-error").hidden = true;
    el("login-password").value = "";
    el("login-modal").showModal();
    el("login-password").focus();
  }

  function openConfirmModal(containerName, action) {
    state.confirmTarget = { name: containerName, action };
    el("confirm-title").textContent = (action === "stop" ? "Stop " : "Restart ") + containerName + "?";
    el("confirm-desc").textContent =
      action === "stop"
        ? "This will stop container \"" + containerName + "\" until you start it again."
        : "This will briefly interrupt service while container \"" + containerName + "\" restarts.";
    el("confirm-submit").textContent = action === "stop" ? "Stop Container" : "Restart Container";
    el("confirm-modal").showModal();
  }

  async function executeContainerAction(containerName, action) {
    state.pendingActions.add(containerName);
    if (state.snap) renderServices(state.snap);

    try {
      const resp = await fetch(
        "/api/containers/" + encodeURIComponent(containerName) + "/" + encodeURIComponent(action),
        { method: "POST", credentials: "same-origin" }
      );
      const data = await resp.json().catch(() => ({}));
      if (resp.status === 401) {
        state.authenticated = false;
        updateAuthButton();
        showToast("Session expired. Unlock controls to continue.", true);
        return false;
      }
      if (!resp.ok) {
        showToast(data.error || ("Action failed (HTTP " + resp.status + ")"), true);
        return false;
      }
      showToast(containerName + " " + action + " requested", false);
      return true;
    } catch (_) {
      showToast("Network error running " + action + " on " + containerName, true);
      return false;
    } finally {
      state.pendingActions.delete(containerName);
      if (state.snap) renderServices(state.snap);
    }
  }

  function formatLogTimestamp(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    const pad2 = (n) => String(n).padStart(2, "0");
    const pad3 = (n) => String(n).padStart(3, "0");
    return (
      pad2(d.getHours()) + ":" +
      pad2(d.getMinutes()) + ":" +
      pad2(d.getSeconds()) + "." +
      pad3(d.getMilliseconds())
    );
  }

  function setLogsStatus(kind, label) {
    const pill = el("logs-status-pill");
    pill.className = "pill pill-" + kind;
    el("logs-status-text").textContent = label;
  }

  function showLogsError(msg) {
    const errEl = el("logs-error");
    errEl.textContent = msg;
    errEl.hidden = false;
    el("logs-empty").hidden = true;
  }

  function clearLogsError() {
    const errEl = el("logs-error");
    errEl.textContent = "";
    errEl.hidden = true;
  }

  function matchesLogFilter(entry) {
    const q = logsState.filter.trim().toLowerCase();
    if (!q) return true;
    if (entry.text.toLowerCase().includes(q)) return true;
    if (logsState.showTs && entry.tsFmt && (entry.tsFmt.toLowerCase().includes(q) || entry.ts.toLowerCase().includes(q))) {
      return true;
    }
    return false;
  }

  function createLogRow(entry) {
    const row = document.createElement("div");
    row.className = "log-line" + (entry.stream === "stderr" ? " log-line-stderr" : "");

    const tsSpan = document.createElement("span");
    tsSpan.className = "log-ts";
    tsSpan.textContent = entry.tsFmt || "";
    if (entry.ts) tsSpan.title = entry.ts;

    const textSpan = document.createElement("span");
    textSpan.className = "log-text";
    textSpan.textContent = entry.text;

    row.appendChild(tsSpan);
    row.appendChild(textSpan);
    entry._node = row;
    return row;
  }

  function updateLogsEmptyAndMatches() {
    const total = logsState.lines.length;
    const hasFilter = logsState.filter.trim().length > 0;
    const countEl = el("logs-match-count");
    const emptyEl = el("logs-empty");
    const out = el("logs-output");

    if (hasFilter) {
      const visible = out.childElementCount;
      countEl.textContent = visible + " / " + total;
      countEl.hidden = false;
    } else {
      countEl.hidden = true;
    }

    if (logsState.errored) {
      emptyEl.hidden = true;
      return;
    }
    if (total === 0) {
      emptyEl.textContent = "No log output for this container";
      emptyEl.hidden = false;
    } else if (hasFilter && out.childElementCount === 0) {
      emptyEl.textContent = "No matching log lines";
      emptyEl.hidden = false;
    } else {
      emptyEl.hidden = true;
    }
  }

  function scrollLogsToBottom() {
    const out = el("logs-output");
    out.scrollTop = out.scrollHeight;
  }

  function syncLogsScrollPin() {
    const out = el("logs-output");
    const nearBottom = out.scrollHeight - out.scrollTop - out.clientHeight <= 24;
    logsState.autoScroll = nearBottom;
    el("logs-jump-bottom").hidden = nearBottom;
  }

  function renderAllLogRows() {
    const out = el("logs-output");
    out.textContent = "";
    const frag = document.createDocumentFragment();
    for (const entry of logsState.lines) {
      entry._node = null;
      if (matchesLogFilter(entry)) {
        frag.appendChild(createLogRow(entry));
      }
    }
    out.appendChild(frag);
    updateLogsEmptyAndMatches();
    if (logsState.autoScroll) {
      scrollLogsToBottom();
    }
    syncLogsScrollPin();
  }

  function appendLogEntry(entry) {
    logsState.lines.push(entry);
    if (logsState.lines.length > MAX_LOG_LINES) {
      const dropped = logsState.lines.shift();
      if (dropped && dropped._node && dropped._node.parentNode) {
        dropped._node.parentNode.removeChild(dropped._node);
        dropped._node = null;
      }
    }
    if (matchesLogFilter(entry)) {
      el("logs-output").appendChild(createLogRow(entry));
      if (logsState.autoScroll) {
        scrollLogsToBottom();
      }
    }
    updateLogsEmptyAndMatches();
  }

  function handleIncomingLog(msg) {
    const entry = {
      stream: msg.stream === "stderr" ? "stderr" : "stdout",
      ts: typeof msg.ts === "string" ? msg.ts : "",
      tsFmt: formatLogTimestamp(typeof msg.ts === "string" ? msg.ts : ""),
      text: typeof msg.text === "string" ? msg.text : "",
      _node: null,
    };
    if (logsState.paused) {
      logsState.pausedQueue.push(entry);
      if (logsState.pausedQueue.length > MAX_LOG_LINES) {
        logsState.pausedQueue.shift();
      }
      return;
    }
    appendLogEntry(entry);
  }

  function abortLogStream() {
    if (logsState.controller) {
      logsState.controller.abort();
      logsState.controller = null;
    }
  }

  function restoreLogsFocus() {
    const container = logsState.container;
    const trigger = logsState.triggerEl;
    logsState.triggerEl = null;
    if (trigger && trigger.isConnected) {
      trigger.focus({ preventScroll: true });
      return;
    }
    if (container) {
      const match = Array.from(el("services-root").querySelectorAll("button.act-btn")).find(
        (b) => b.dataset.container === container && b.dataset.action === "logs"
      );
      if (match) match.focus({ preventScroll: true });
    }
  }

  function closeLogsModal() {
    abortLogStream();
    const modal = el("logs-modal");
    if (modal.open) {
      modal.close();
    } else {
      restoreLogsFocus();
    }
  }

  function openLogsModal(containerName, triggerBtn) {
    abortLogStream();
    logsState.container = containerName;
    logsState.triggerEl = triggerBtn || null;
    logsState.paused = false;
    logsState.filter = "";
    logsState.tail = Number(el("logs-tail").value) || 250;

    el("logs-title").textContent = containerName;
    el("logs-filter").value = "";
    el("logs-pause").textContent = "Pause";
    el("logs-pause").setAttribute("aria-pressed", "false");
    el("logs-ts").setAttribute("aria-pressed", String(logsState.showTs));
    el("logs-wrap").setAttribute("aria-pressed", String(logsState.wrap));
    el("logs-output").classList.toggle("show-ts", logsState.showTs);
    el("logs-output").classList.toggle("wrap", logsState.wrap);

    const modal = el("logs-modal");
    if (!modal.open) {
      modal.showModal();
    }
    connectLogStream();
  }

  function processLogFrame(rawLine) {
    const trimmed = rawLine.trim();
    if (!trimmed) return true;
    let msg;
    try {
      msg = JSON.parse(trimmed);
    } catch (_) {
      return true;
    }
    if (msg.type === "ping") return true;
    if (msg.type === "error") {
      logsState.errored = true;
      setLogsStatus("error", "Error");
      showLogsError(msg.error || "Log stream error");
      return false;
    }
    if (msg.type === "log") {
      handleIncomingLog(msg);
    }
    return true;
  }

  async function connectLogStream() {
    abortLogStream();
    const controller = new AbortController();
    logsState.controller = controller;
    logsState.lines = [];
    logsState.pausedQueue = [];
    logsState.connected = false;
    logsState.paused = false;
    logsState.ended = false;
    logsState.errored = false;
    logsState.autoScroll = true;

    el("logs-pause").textContent = "Pause";
    el("logs-pause").setAttribute("aria-pressed", "false");
    el("logs-output").textContent = "";
    el("logs-jump-bottom").hidden = true;
    el("logs-empty").hidden = true;
    el("logs-match-count").hidden = true;
    clearLogsError();
    setLogsStatus("connecting", "Connecting");

    const url =
      "/api/containers/" +
      encodeURIComponent(logsState.container) +
      "/logs?tail=" +
      encodeURIComponent(String(logsState.tail));

    try {
      const resp = await fetch(url, {
        credentials: "same-origin",
        referrerPolicy: "same-origin",
        signal: controller.signal,
      });

      if (logsState.controller !== controller) return;

      if (resp.status === 401) {
        closeLogsModal();
        state.authenticated = false;
        updateAuthButton();
        if (state.snap) renderServices(state.snap);
        showToast("Session expired. Unlock controls to continue.", true);
        return;
      }

      if (!resp.ok) {
        const data = await resp.json().catch(() => ({}));
        logsState.errored = true;
        setLogsStatus("error", "Error");
        showLogsError(data.error || ("Failed to load logs (HTTP " + resp.status + ")"));
        return;
      }

      logsState.connected = true;
      setLogsStatus(logsState.paused ? "paused" : "live", logsState.paused ? "Paused" : "Live");
      updateLogsEmptyAndMatches();

      if (!resp.body) {
        logsState.ended = true;
        setLogsStatus("ended", "Ended");
        return;
      }

      const reader = resp.body.getReader();
      const decoder = new TextDecoder("utf-8");
      let remainder = "";

      while (true) {
        const { value, done } = await reader.read();
        if (logsState.controller !== controller) return;

        if (done) {
          remainder += decoder.decode();
          break;
        }

        remainder += decoder.decode(value, { stream: true });
        let nlIdx;
        while ((nlIdx = remainder.indexOf("\n")) !== -1) {
          const rawLine = remainder.slice(0, nlIdx);
          remainder = remainder.slice(nlIdx + 1);
          if (!processLogFrame(rawLine)) {
            abortLogStream();
            return;
          }
        }
      }

      if (!processLogFrame(remainder)) {
        abortLogStream();
        return;
      }

      if (logsState.controller === controller && !logsState.errored) {
        logsState.ended = true;
        setLogsStatus("ended", "Ended");
        updateLogsEmptyAndMatches();
      }
    } catch (err) {
      if (err && err.name === "AbortError") return;
      if (logsState.controller !== controller) return;
      logsState.errored = true;
      setLogsStatus("error", "Error");
      showLogsError("Log stream disconnected");
    }
  }

  async function copyVisibleLogs() {
    const visible = logsState.lines.filter(matchesLogFilter);
    if (visible.length === 0) {
      showToast("No visible log lines to copy", true);
      return;
    }
    const text = visible
      .map((line) => (logsState.showTs && line.tsFmt ? line.tsFmt + " " : "") + line.text)
      .join("\n");

    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
      } else {
        const modal = el("logs-modal");
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.setAttribute("readonly", "");
        ta.style.position = "fixed";
        ta.style.opacity = "0";
        modal.appendChild(ta);
        try {
          ta.focus();
          ta.select();
          if (!document.execCommand("copy")) {
            throw new Error("copy failed");
          }
        } finally {
          modal.removeChild(ta);
          el("logs-copy").focus({ preventScroll: true });
        }
      }
      showToast("Copied " + visible.length + " log line" + (visible.length === 1 ? "" : "s"), false);
    } catch (_) {
      showToast("Failed to copy logs to clipboard", true);
    }
  }

  function connectSSE() {
    if (state.es) state.es.close();
    const es = new EventSource("/api/events");
    state.es = es;

    es.onopen = () => {
      setStreamState("live", "Live");
    };
    es.onmessage = (evt) => {
      try {
        const snap = JSON.parse(evt.data);
        setStreamState("live", "Live");
        render(snap);
      } catch (_) {
        // Ignore malformed frame.
      }
    };
    es.onerror = () => {
      setStreamState("reconnecting", "Reconnecting...");
    };
  }

  // Wire events
  el("reload-cfg-btn").addEventListener("click", async () => {
    if (state.reloadingConfig) return;
    state.reloadingConfig = true;
    updateAuthButton();
    try {
      const resp = await fetch("/api/config/reload", {
        method: "POST",
        credentials: "same-origin",
      });
      const data = await resp.json().catch(() => ({}));
      if (resp.status === 401) {
        closeLogsModal();
        state.authenticated = false;
        updateAuthButton();
        if (state.snap) renderServices(state.snap);
        showToast("Session expired. Unlock controls to continue.", "error");
        return;
      }
      if (!resp.ok) {
        showToast(data.error || ("Config reload failed (HTTP " + resp.status + ")"), "error");
        return;
      }
      const restartKeys = Array.isArray(data.restart_required) ? data.restart_required : [];
      if (restartKeys.length > 0) {
        showToast("Config reloaded — restart required for: " + restartKeys.join(", "), "warn");
      } else {
        showToast("Config reloaded", false);
      }
    } catch (_) {
      showToast("Network error reloading config", "error");
    } finally {
      state.reloadingConfig = false;
      updateAuthButton();
    }
  });

  el("auth-btn").addEventListener("click", async () => {
    if (state.authenticated) {
      closeLogsModal();
      try {
        const resp = await fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" });
        if (!resp.ok) {
          showToast("Failed to lock controls (HTTP " + resp.status + ")", true);
          return;
        }
      } catch (_) {
        showToast("Network error locking controls", true);
        return;
      }
      state.authenticated = false;
      updateAuthButton();
      if (state.snap) renderServices(state.snap);
      showToast("Controls locked", false);
    } else {
      openLoginModal();
    }
  });

  el("login-cancel").addEventListener("click", () => el("login-modal").close());
  el("login-form").addEventListener("submit", async (evt) => {
    evt.preventDefault();
    const pw = el("login-password").value;
    const errEl = el("login-error");
    const submitBtn = el("login-submit");
    errEl.hidden = true;
    submitBtn.disabled = true;

    try {
      const resp = await fetch("/api/auth/login", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ password: pw }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        errEl.textContent = data.error || "Unlock failed";
        errEl.hidden = false;
        return;
      }
      state.authenticated = true;
      el("login-modal").close();
      updateAuthButton();
      if (state.snap) renderServices(state.snap);
      showToast("Container controls unlocked", false);
    } catch (_) {
      errEl.textContent = "Network error while unlocking";
      errEl.hidden = false;
    } finally {
      submitBtn.disabled = false;
    }
  });

  el("confirm-cancel").addEventListener("click", () => el("confirm-modal").close());
  el("confirm-form").addEventListener("submit", async (evt) => {
    evt.preventDefault();
    if (!state.confirmTarget) return;
    const { name, action } = state.confirmTarget;
    el("confirm-modal").close();
    state.confirmTarget = null;
    await executeContainerAction(name, action);
  });

  // Logs modal events
  el("logs-close").addEventListener("click", closeLogsModal);
  el("logs-modal").addEventListener("close", () => {
    abortLogStream();
    restoreLogsFocus();
  });
  el("logs-modal").addEventListener("click", (evt) => {
    if (evt.target === el("logs-modal")) {
      closeLogsModal();
    }
  });
  window.addEventListener("beforeunload", abortLogStream);

  el("logs-tail").addEventListener("change", (evt) => {
    logsState.tail = Number(evt.target.value) || 250;
    if (logsState.container) {
      connectLogStream();
    }
  });

  el("logs-filter").addEventListener("input", (evt) => {
    logsState.filter = evt.target.value;
    renderAllLogRows();
  });

  el("logs-pause").addEventListener("click", () => {
    logsState.paused = !logsState.paused;
    const btn = el("logs-pause");
    btn.textContent = logsState.paused ? "Resume" : "Pause";
    btn.setAttribute("aria-pressed", String(logsState.paused));

    if (!logsState.paused && logsState.pausedQueue.length > 0) {
      const queued = logsState.pausedQueue;
      logsState.pausedQueue = [];
      for (const entry of queued) {
        logsState.lines.push(entry);
      }
      if (logsState.lines.length > MAX_LOG_LINES) {
        logsState.lines = logsState.lines.slice(logsState.lines.length - MAX_LOG_LINES);
      }
      renderAllLogRows();
    }

    if (!logsState.errored) {
      if (logsState.ended) {
        setLogsStatus("ended", "Ended");
      } else if (logsState.paused) {
        setLogsStatus("paused", "Paused");
      } else if (logsState.connected) {
        setLogsStatus("live", "Live");
      } else {
        setLogsStatus("connecting", "Connecting");
      }
    }
  });

  el("logs-ts").addEventListener("click", () => {
    logsState.showTs = !logsState.showTs;
    el("logs-ts").setAttribute("aria-pressed", String(logsState.showTs));
    el("logs-output").classList.toggle("show-ts", logsState.showTs);
    if (logsState.filter.trim().length > 0) {
      renderAllLogRows();
    }
  });

  el("logs-wrap").addEventListener("click", () => {
    logsState.wrap = !logsState.wrap;
    el("logs-wrap").setAttribute("aria-pressed", String(logsState.wrap));
    el("logs-output").classList.toggle("wrap", logsState.wrap);
  });

  el("logs-copy").addEventListener("click", copyVisibleLogs);

  el("logs-output").addEventListener("scroll", syncLogsScrollPin);

  el("logs-jump-bottom").addEventListener("click", () => {
    logsState.autoScroll = true;
    el("logs-jump-bottom").hidden = true;
    scrollLogsToBottom();
  });

  // Boot
  refreshAuth();
  connectSSE();
})();
