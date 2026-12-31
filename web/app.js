(function () {
  "use strict";

  const el = (id) => document.getElementById(id);

  const state = {
    snap: null,
    authenticated: false,
    readOnly: true,
    pendingActions: new Set(),
    confirmTarget: null,
    toastTimer: null,
    es: null,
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

  function showToast(msg, isError) {
    const t = el("toast");
    t.textContent = msg;
    t.classList.toggle("toast-error", Boolean(isError));
    t.hidden = false;
    clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => { t.hidden = true; }, 3200);
  }

  function setStreamState(kind, label) {
    const pill = el("stream-pill");
    pill.className = "pill pill-" + kind;
    el("stream-text").textContent = label;
  }

  function updateAuthButton() {
    const btn = el("auth-btn");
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

    const db = el("docker-banner");
    if (snap.docker_error) {
      db.textContent = "Docker telemetry degraded: " + snap.docker_error;
      db.hidden = false;
    } else {
      db.hidden = true;
    }
  }

  function renderTelemetry(snap) {
    const host = snap.host || {};

    // CPU & Temperature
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

    // Memory
    const memTotal = host.mem_total_bytes || 0;
    const memUsed = host.mem_used_bytes || 0;
    const memAvail = host.mem_avail_bytes || 0;
    const memPct = Number(host.mem_used_percent) || 0;
    el("val-mem").textContent = fmtBytes(memUsed, false) + " / " + fmtBytes(memTotal, false);
    el("sub-mem").textContent = memPct.toFixed(0) + "% used · " + fmtBytes(memAvail, false) + " free";
    setBar(el("bar-mem"), memPct);

    // Storage
    const mounts = snap.mounts || [];
    const cardStorage = el("card-storage");
    const badgeStorage = el("badge-storage");
    const primaryMount = mounts.find((m) => m.require_mount) || mounts[0];
    const unmounted = mounts.find((m) => m.require_mount && !m.mounted);

    if (mounts.length === 0) {
      el("lbl-storage").textContent = "Storage";
      el("val-storage").textContent = "None configured";
      el("sub-storage").textContent = "Add [[mounts]] in config.toml";
      setBar(el("bar-storage"), 0);
      cardStorage.classList.remove("state-danger");
      badgeStorage.hidden = true;
    } else if (unmounted) {
      el("lbl-storage").textContent = "Storage (" + unmounted.path + ")";
      el("val-storage").textContent = "UNMOUNTED";
      el("sub-storage").textContent = unmounted.error ? unmounted.error : unmounted.name + " disconnected";
      cardStorage.classList.add("state-danger");
      badgeStorage.hidden = false;
      setBar(el("bar-storage"), 100);
      el("bar-storage").classList.add("fill-danger");
    } else if (!primaryMount.mounted) {
      el("lbl-storage").textContent = "Storage (" + primaryMount.path + ")";
      el("val-storage").textContent = "OFFLINE";
      el("sub-storage").textContent = primaryMount.error ? primaryMount.error : primaryMount.name + " unavailable";
      cardStorage.classList.add("state-danger");
      badgeStorage.textContent = "OFFLINE";
      badgeStorage.hidden = false;
      setBar(el("bar-storage"), 100);
      el("bar-storage").classList.add("fill-danger");
    } else {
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

    // Network & Power
    const cardNet = el("card-net");
    const badgePower = el("badge-power");
    const net = host.network || {};
    const pwr = host.power;
    const topParts = [];

    cardNet.classList.remove("state-warn", "state-danger");
    badgePower.hidden = true;

    if (pwr) {
      if (pwr.on_battery) {
        topParts.push("BAT " + pwr.battery_percent + "%");
        badgePower.hidden = false;
        badgePower.textContent = "ON BATTERY";
        badgePower.className = pwr.battery_percent <= 25 ? "badge badge-danger" : "badge badge-warn";
        cardNet.classList.add(pwr.battery_percent <= 25 ? "state-danger" : "state-warn");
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

    const subParts = [];
    if (net.primary) {
      subParts.push(
        net.primary.name +
        " ↓" + fmtRate(net.primary.rx_bytes_per_sec) +
        " ↑" + fmtRate(net.primary.tx_bytes_per_sec)
      );
      if (net.primary.wifi_dbm !== undefined && net.primary.wifi_dbm !== null) {
        subParts.push(net.primary.wifi_dbm + " dBm");
      }
    } else if (net.vpn) {
      subParts.push(
        net.vpn.name +
        " ↓" + fmtRate(net.vpn.rx_bytes_per_sec) +
        " ↑" + fmtRate(net.vpn.tx_bytes_per_sec)
      );
    }
    el("sub-net").textContent = subParts.length > 0 ? subParts.join(" · ") : "No network interfaces configured";

    let netBar = 0;
    let netMode = "signal";
    if (pwr && pwr.on_battery) {
      netBar = pwr.battery_percent;
      netMode = "plain";
    } else if (net.primary && net.primary.wifi_quality_pct !== undefined && net.primary.wifi_quality_pct !== null) {
      netBar = net.primary.wifi_quality_pct;
      netMode = "signal";
    } else if (pwr) {
      netBar = pwr.battery_percent;
      netMode = "signal";
    } else if (net.primary && net.primary.up) {
      netBar = 100;
      netMode = "plain";
    }
    setBar(el("bar-net"), netBar, netMode);
    if (pwr && pwr.on_battery) {
      el("bar-net").classList.add(pwr.battery_percent <= 25 ? "fill-danger" : "fill-warn");
    }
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
      inner.style.display = "flex";
      inner.style.flexDirection = "column";
      inner.style.gap = "10px";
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
    const canControl =
      state.authenticated &&
      !state.readOnly &&
      Boolean(containerName) &&
      !item.is_self &&
      (isOther || item.allow_actions !== false) &&
      stateStr !== "missing" &&
      stateStr !== "unknown";

    if (canControl) {
      const ctrls = document.createElement("div");
      ctrls.className = "c-controls";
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
      card.appendChild(ctrls);
    }

    return card;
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
      const items = services.filter((s) => s.group === group);
      if (items.length === 0) continue;

      const sec = document.createElement("section");
      sec.className = "sec";
      const h = document.createElement("h2");
      h.className = "sec-h";
      h.textContent = group;
      sec.appendChild(h);

      const grid = document.createElement("div");
      grid.className = "grid";
      for (const item of items) {
        grid.appendChild(makeCard(item, false));
      }
      sec.appendChild(grid);
      root.appendChild(sec);
    }

    const other = snap.other || [];
    if (other.length > 0) {
      const sec = document.createElement("section");
      sec.className = "sec";
      const h = document.createElement("h2");
      h.className = "sec-h";
      h.textContent = "Other Containers";
      sec.appendChild(h);

      const grid = document.createElement("div");
      grid.className = "grid";
      for (const item of other) {
        grid.appendChild(makeCard(item, true));
      }
      sec.appendChild(grid);
      root.appendChild(sec);
    }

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
  el("auth-btn").addEventListener("click", async () => {
    if (state.authenticated) {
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

  // Boot
  refreshAuth();
  connectSSE();
})();
