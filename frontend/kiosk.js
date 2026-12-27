(() => {
  "use strict";

  const KIOSK_CFG_KEY = "absen_kiosk_cfg_v1";

  const state = {
    apiKey: "",
    deviceName: "Kiosk-Pintu-Depan",
    mode: "AUTO", // AUTO | CHECK_IN | CHECK_OUT
    autoScan: true,
    sound: true,
    stream: null,
    busy: false,
    pauseUntil: 0,
    lastScanAt: 0,
    prevLuma: null,
    bannerTimer: null,
    scanLoopTimer: null,
    wakeLock: null,
    audioCtx: null,
    recent: [],
  };

  const $ = (id) => document.getElementById(id);

  // ==================== HELPERS ====================
  function escapeHtml(val) {
    return String(val ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }

  function getWIBDate() {
    const now = new Date();
    return new Date(now.getTime() + (now.getTimezoneOffset() + 420) * 60000);
  }

  function formatWIBClock(d) {
    const pad = (n) => String(n).padStart(2, "0");
    return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function saveConfig() {
    try {
      localStorage.setItem(
        KIOSK_CFG_KEY,
        JSON.stringify({
          apiKey: state.apiKey,
          deviceName: state.deviceName,
          mode: state.mode,
          autoScan: state.autoScan,
          sound: state.sound,
        })
      );
    } catch {
      // Ignore storage errors
    }
  }

  function loadConfig() {
    try {
      const raw = localStorage.getItem(KIOSK_CFG_KEY);
      if (!raw) return false;
      const parsed = JSON.parse(raw);
      if (parsed && parsed.apiKey) {
        state.apiKey = String(parsed.apiKey);
        state.deviceName = String(parsed.deviceName || "Kiosk-Pintu-Depan");
        state.mode = ["AUTO", "CHECK_IN", "CHECK_OUT"].includes(parsed.mode) ? parsed.mode : "AUTO";
        state.autoScan = parsed.autoScan !== false;
        state.sound = parsed.sound !== false;
        return true;
      }
    } catch {
      // Ignore corrupted config
    }
    return false;
  }

  // ==================== AUDIO & SPEECH FEEDBACK ====================
  function playTone(type) {
    if (!state.sound) return;
    try {
      const AudioCtx = window.AudioContext || window.webkitAudioContext;
      if (!AudioCtx) return;
      if (!state.audioCtx) state.audioCtx = new AudioCtx();
      if (state.audioCtx.state === "suspended") {
        state.audioCtx.resume().catch(() => {});
      }
      const ctx = state.audioCtx;
      const now = ctx.currentTime;

      const beep = (freq, startOffset, dur, gainVal) => {
        const osc = ctx.createOscillator();
        const gain = ctx.createGain();
        osc.type = "sine";
        osc.frequency.setValueAtTime(freq, now + startOffset);
        gain.gain.setValueAtTime(0.001, now + startOffset);
        gain.gain.exponentialRampToValueAtTime(gainVal, now + startOffset + 0.02);
        gain.gain.exponentialRampToValueAtTime(0.001, now + startOffset + dur);
        osc.connect(gain);
        gain.connect(ctx.destination);
        osc.start(now + startOffset);
        osc.stop(now + startOffset + dur + 0.02);
      };

      if (type === "ok") {
        beep(587.33, 0, 0.14, 0.18); // D5
        beep(880.0, 0.13, 0.22, 0.2); // A5
      } else if (type === "warn") {
        beep(440.0, 0, 0.18, 0.14);
      } else {
        beep(240.0, 0, 0.22, 0.15);
      }
    } catch {
      // Ignore Web Audio errors
    }
  }

  function speakGreeting(text) {
    if (!state.sound || !("speechSynthesis" in window)) return;
    try {
      window.speechSynthesis.cancel();
      const utter = new SpeechSynthesisUtterance(text);
      utter.lang = "id-ID";
      utter.rate = 1.05;
      window.speechSynthesis.speak(utter);
    } catch {
      // Ignore TTS errors
    }
  }

  // ==================== WAKE LOCK & CLOCK ====================
  async function requestWakeLock() {
    const ind = $("wakelock-indicator");
    if (!("wakeLock" in navigator)) {
      ind.textContent = "WakeLock tidak didukung";
      return;
    }
    try {
      state.wakeLock = await navigator.wakeLock.request("screen");
      ind.textContent = "Layar Tetap Menyala";
      state.wakeLock.addEventListener("release", () => {
        ind.textContent = "WakeLock dilepas";
      });
    } catch {
      ind.textContent = "Tap layar untuk aktifkan WakeLock";
    }
  }

  function startClock() {
    const update = () => {
      const wib = getWIBDate();
      $("kiosk-clock").textContent = formatWIBClock(wib);
      const days = ["Minggu", "Senin", "Selasa", "Rabu", "Kamis", "Jumat", "Sabtu"];
      const months = ["Jan", "Feb", "Mar", "Apr", "Mei", "Jun", "Jul", "Agu", "Sep", "Okt", "Nov", "Des"];
      $("kiosk-date").textContent = `${days[wib.getDay()]}, ${wib.getDate()} ${months[wib.getMonth()]} ${wib.getFullYear()} · WIB`;
    };
    update();
    setInterval(update, 1000);
  }

  // ==================== HEALTH & KIOSK KEY CHECK ====================
  async function checkKioskStatus(apiKey) {
    const resp = await fetch("/api/v1/kiosk/status", {
      headers: { "X-Kiosk-Key": apiKey },
    });
    let data = {};
    try {
      data = await resp.json();
    } catch {
      data = { status: "HTTP_ERROR", message: `HTTP ${resp.status}` };
    }
    return { ok: resp.ok, status: resp.status, data };
  }

  async function refreshHealthPill() {
    const pill = $("kiosk-health-pill");
    try {
      const resp = await fetch("/health");
      const data = await resp.json();
      if (resp.ok && data.status === "UP") {
        pill.textContent = "ONLINE";
        pill.className = "pill pill-ok";
      } else {
        pill.textContent = data.status || "DEGRADED";
        pill.className = "pill pill-warn";
      }
    } catch {
      pill.textContent = "OFFLINE";
      pill.className = "pill pill-err";
    }
  }

  // ==================== CAMERA & SNAPSHOT ====================
  async function startCamera() {
    const stage = $("kiosk-stage");
    const phText = $("cam-placeholder-text");
    const retryBtn = $("btn-retry-cam");
    retryBtn.classList.add("hidden");

    if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
      phText.textContent = "Kamera tidak tersedia. Pastikan membuka lewat HTTPS dan izinkan akses kamera.";
      retryBtn.classList.remove("hidden");
      return;
    }

    stopCamera();
    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        video: { facingMode: "user", width: { ideal: 640 }, height: { ideal: 480 } },
        audio: false,
      });
      state.stream = stream;
      const vid = $("kiosk-video");
      vid.srcObject = stream;
      stage.classList.add("cam-ready");
      setStageState("idle", state.autoScan ? "Auto-Scan aktif — hadapkan wajah ke kamera" : "Tekan 'Absen Sekarang'");
    } catch (err) {
      phText.textContent = `Gagal menyalakan kamera: ${err.message}`;
      retryBtn.classList.remove("hidden");
      setStageState("err", "Kamera tidak aktif");
    }
  }

  function stopCamera() {
    if (state.stream) {
      state.stream.getTracks().forEach((t) => t.stop());
      state.stream = null;
    }
    const vid = $("kiosk-video");
    vid.srcObject = null;
    $("kiosk-stage").classList.remove("cam-ready");
    state.prevLuma = null;
  }

  function captureSnapshot(maxWidth = 640) {
    return new Promise((resolve, reject) => {
      const vid = $("kiosk-video");
      const vw = vid.videoWidth;
      const vh = vid.videoHeight;
      if (!vw || !vh) {
        reject(new Error("Kamera belum siap."));
        return;
      }
      const scale = vw > maxWidth ? maxWidth / vw : 1;
      const canvas = $("kiosk-capture-canvas");
      canvas.width = Math.round(vw * scale);
      canvas.height = Math.round(vh * scale);
      const ctx = canvas.getContext("2d");
      ctx.drawImage(vid, 0, 0, canvas.width, canvas.height);
      canvas.toBlob(
        (blob) => (blob ? resolve(blob) : reject(new Error("Gagal mengambil frame kamera."))),
        "image/jpeg",
        0.86
      );
    });
  }

  // Deteksi gerakan ringan pada area tengah kamera (64x48 grayscale) agar hemat CPU
  function computeCenterMotion() {
    const vid = $("kiosk-video");
    if (!vid.videoWidth || !vid.videoHeight) return 0;

    const w = 64;
    const h = 48;
    const canvas = $("kiosk-motion-canvas");
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }
    const ctx = canvas.getContext("2d", { willReadFrequently: true });
    ctx.drawImage(vid, 0, 0, w, h);
    const data = ctx.getImageData(16, 8, 32, 32).data; // Area oval tengah
    const cur = new Uint8Array(32 * 32);
    for (let i = 0, p = 0; i < cur.length; i++, p += 4) {
      cur[i] = (data[p] * 77 + data[p + 1] * 150 + data[p + 2] * 29) >> 8;
    }

    if (!state.prevLuma) {
      state.prevLuma = cur;
      return 999; // Scan awal segera setelah kamera siap
    }

    let diffSum = 0;
    for (let i = 0; i < cur.length; i++) {
      diffSum += Math.abs(cur[i] - state.prevLuma[i]);
    }
    state.prevLuma = cur;
    return diffSum / cur.length;
  }

  // ==================== STAGE UI & RESULT BANNER ====================
  function setStageState(stageType, pillText) {
    const stage = $("kiosk-stage");
    stage.classList.remove("state-idle", "state-scanning", "state-ok", "state-warn", "state-err");
    stage.classList.add(`state-${stageType}`);

    const pill = $("scan-status-pill");
    pill.textContent = pillText;
    if (stageType === "ok") pill.className = "pill pill-ok";
    else if (stageType === "warn") pill.className = "pill pill-warn";
    else if (stageType === "err") pill.className = "pill pill-err";
    else pill.className = "pill pill-info";
  }

  function showBanner(kind, badgeText, title, sub, metaText, durationMs) {
    const banner = $("kiosk-banner");
    banner.className = `kiosk-banner banner-${kind}`;
    $("banner-badge").textContent = badgeText;
    $("banner-badge").className = `pill ${kind === "ok" ? "pill-ok" : kind === "warn" ? "pill-warn" : "pill-err"}`;
    $("banner-title").textContent = title;
    $("banner-sub").textContent = sub;
    $("banner-meta").textContent = metaText || "";

    if (state.bannerTimer) clearTimeout(state.bannerTimer);
    state.bannerTimer = setTimeout(() => {
      banner.classList.add("hidden");
      if (!state.busy) {
        setStageState("idle", state.autoScan ? "Auto-Scan aktif — hadapkan wajah ke kamera" : "Tekan 'Absen Sekarang'");
      }
    }, durationMs);
  }

  function pushRecent(entry) {
    state.recent.unshift(entry);
    if (state.recent.length > 4) state.recent.pop();
    const list = $("recent-list");
    list.innerHTML = state.recent
      .map(
        (r) => `
      <div class="recent-item">
        <div>
          <strong>${escapeHtml(r.name)}</strong>
          <span class="muted xsmall">(${escapeHtml(r.userId)})</span>
        </div>
        <div style="display:flex;align-items:center;gap:6px;">
          <span class="pill pill-info">${escapeHtml(r.action)}</span>
          <span class="pill ${r.punctuality === "ON_TIME" || r.punctuality === "NORMAL" ? "pill-ok" : "pill-warn"}">${escapeHtml(r.punctuality)}</span>
          <span class="muted xsmall">${escapeHtml(r.time)}</span>
        </div>
      </div>`
      )
      .join("");
  }

  // ==================== KIOSK ATTENDANCE SCAN ====================
  async function performScan(isManual) {
    if (state.busy || !state.stream) return;

    state.busy = true;
    state.lastScanAt = Date.now();
    $("btn-scan-now").disabled = true;
    setStageState("scanning", "Mengenali wajah...");

    try {
      const blob = await captureSnapshot(640);
      const fd = new FormData();
      fd.append("image", blob, "kiosk.jpg");
      fd.append("check_type", state.mode);
      fd.append("device_info", state.deviceName);
      fd.append("log_unknown", isManual ? "true" : "false");

      const t0 = performance.now();
      const resp = await fetch("/api/v1/kiosk/attend", {
        method: "POST",
        headers: { "X-Kiosk-Key": state.apiKey },
        body: fd,
      });
      const totalMs = Math.round(performance.now() - t0);

      let data = {};
      try {
        data = await resp.json();
      } catch {
        data = { status: "HTTP_ERROR", message: `HTTP ${resp.status}` };
      }

      if (resp.status === 401 || resp.status === 503) {
        if (data.status === "INVALID_KIOSK_KEY" || data.status === "KIOSK_DISABLED") {
          stopAutoScanLoop();
          setStageState("err", data.status);
          showBanner("err", data.status, "Kiosk Tidak Terotorisasi", data.message || "Periksa KIOSK_API_KEY.", "", 5000);
          return;
        }
      }

      const st = String(data.status || "ERROR").toUpperCase();

      if (st === "MATCH") {
        const displayName = data.full_name || data.user_id || "Karyawan";
        const actLabel = data.action === "CHECK_OUT" ? "CHECK-OUT" : "CHECK-IN";
        const ev = data.attendance_eval || {};
        const punct = ev.punctuality || "NORMAL";
        const extraMin = ev.diff_minutes > 0 ? ` (${ev.diff_minutes} mnt)` : "";
        const timeStr = formatWIBClock(getWIBDate());

        setStageState("ok", `${actLabel} Berhasil!`);
        playTone("ok");
        speakGreeting(`Halo ${displayName}, ${actLabel === "CHECK-IN" ? "absen masuk" : "absen pulang"} berhasil`);

        showBanner(
          "ok",
          `${actLabel} · ${punct}${extraMin}`,
          `Halo, ${displayName}!`,
          `Tercatat pukul ${timeStr} WIB (${data.user_id})`,
          `Sim ${(Number(data.similarity_score || 0) * 100).toFixed(1)}% · ${totalMs} ms`,
          3800
        );
        pushRecent({
          name: displayName,
          userId: data.user_id,
          action: data.action || "CHECK_IN",
          punctuality: punct,
          time: timeStr,
        });
        state.pauseUntil = Date.now() + 4000;
      } else if (st === "COOLDOWN") {
        const displayName = data.full_name || data.user_id || "Karyawan";
        setStageState("warn", "Sudah Absen (Cooldown)");
        playTone("warn");
        showBanner(
          "warn",
          "COOLDOWN",
          `${displayName} sudah absen`,
          data.message || "Anda baru saja melakukan absensi.",
          `${totalMs} ms`,
          3200
        );
        state.pauseUntil = Date.now() + 3500;
      } else if (st === "AMBIGUOUS") {
        setStageState("warn", "Posisikan wajah lebih jelas");
        playTone("warn");
        showBanner("warn", "AMBIGUOUS", "Wajah Kurang Jelas", data.message || "Dekatkan wajah ke bingkai oval.", `${totalMs} ms`, 2400);
        state.pauseUntil = Date.now() + 2200;
      } else if (st === "NO_FACE") {
        // Diam & halus jika sedang Auto-Scan (tidak membunyikan error saat ruangan kosong)
        if (isManual) {
          setStageState("warn", "Wajah tidak terdeteksi");
          showBanner("warn", "NO_FACE", "Wajah Tidak Terdeteksi", "Pastikan wajah berada di dalam bingkai oval.", "", 2000);
        } else {
          setStageState("idle", "Menunggu wajah di depan kamera...");
        }
        state.pauseUntil = Date.now() + 1400;
      } else if (st === "MULTIPLE_FACES" || st === "FACE_TOO_SMALL" || st === "LOW_CONFIDENCE") {
        setStageState("warn", st.replace(/_/g, " "));
        if (isManual) playTone("warn");
        showBanner("warn", st, "Posisi Wajah Perlu Disesuaikan", data.message || "Hadapkan 1 wajah jelas ke kamera.", "", 2200);
        state.pauseUntil = Date.now() + 2000;
      } else {
        setStageState("err", st);
        playTone("err");
        showBanner("err", st, "Wajah Belum Dikenali", data.message || "Silakan coba lagi atau hubungi Admin.", `${totalMs} ms`, 2500);
        state.pauseUntil = Date.now() + 2200;
      }
    } catch (err) {
      setStageState("err", "Koneksi bermasalah");
      if (isManual) {
        playTone("err");
        showBanner("err", "NETWORK_ERROR", "Gagal Terhubung ke Server", err.message, "", 3000);
      }
      state.pauseUntil = Date.now() + 2500;
    } finally {
      state.busy = false;
      $("btn-scan-now").disabled = false;
    }
  }

  function startAutoScanLoop() {
    stopAutoScanLoop();
    state.scanLoopTimer = setInterval(() => {
      if (!state.autoScan || state.busy || !state.stream) return;
      const now = Date.now();
      if (now < state.pauseUntil) return;

      const motion = computeCenterMotion();
      const sinceLast = now - state.lastScanAt;
      // Trigger jika ada gerakan wajah (> 7.5 luma) ATAU cek periodik lembut tiap 2.8 detik
      if (motion >= 7.5 || sinceLast >= 2800) {
        performScan(false);
      }
    }, 500);
  }

  function stopAutoScanLoop() {
    if (state.scanLoopTimer) {
      clearInterval(state.scanLoopTimer);
      state.scanLoopTimer = null;
    }
  }

  // ==================== VIEWS & MODE CONTROLS ====================
  function syncModeButtons() {
    document.querySelectorAll(".mode-btn").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.mode === state.mode);
    });
  }

  function syncToggleButtons() {
    const autoBtn = $("btn-toggle-autoscan");
    autoBtn.textContent = `Auto-Scan: ${state.autoScan ? "ON" : "OFF"}`;
    autoBtn.classList.toggle("active-toggle", state.autoScan);

    const soundBtn = $("btn-toggle-sound");
    soundBtn.textContent = `Suara: ${state.sound ? "ON" : "OFF"}`;
    soundBtn.classList.toggle("active-toggle", state.sound);
  }

  function showSetupView(errorMsg) {
    stopAutoScanLoop();
    stopCamera();
    $("view-kiosk").classList.add("hidden");
    $("view-setup").classList.remove("hidden");

    $("setup-key").value = state.apiKey;
    $("setup-device").value = state.deviceName;
    $("setup-autoscan").checked = state.autoScan;
    $("setup-sound").checked = state.sound;

    const errEl = $("setup-error");
    if (errorMsg) {
      errEl.textContent = errorMsg;
      errEl.classList.remove("hidden");
    } else {
      errEl.classList.add("hidden");
    }
  }

  async function enterKioskView(statusData) {
    $("view-setup").classList.add("hidden");
    $("view-kiosk").classList.remove("hidden");

    $("kiosk-device-title").textContent = state.deviceName;
    if (statusData && statusData.work_start && statusData.work_end) {
      $("kiosk-schedule-info").textContent = `Shift: ${statusData.work_start}–${statusData.work_end} WIB · Cooldown ${statusData.cooldown_seconds || 0}s`;
    }
    syncModeButtons();
    syncToggleButtons();
    refreshHealthPill();
    requestWakeLock();
    await startCamera();
    startAutoScanLoop();
  }

  async function handleSetupSubmit(e) {
    e.preventDefault();
    const errEl = $("setup-error");
    errEl.classList.add("hidden");

    const apiKey = $("setup-key").value.trim();
    const deviceName = $("setup-device").value.trim() || "Kiosk-Pintu-Depan";
    if (!apiKey) {
      errEl.textContent = "Kiosk API Key wajib diisi.";
      errEl.classList.remove("hidden");
      return;
    }

    const btn = $("btn-setup-submit");
    btn.disabled = true;
    btn.textContent = "Memverifikasi Kiosk Key...";

    try {
      const check = await checkKioskStatus(apiKey);
      if (!check.ok) {
        errEl.textContent = `${check.data.status || check.status}: ${check.data.message || "Kiosk API Key ditolak server."}`;
        errEl.classList.remove("hidden");
        return;
      }

      state.apiKey = apiKey;
      state.deviceName = deviceName;
      state.autoScan = $("setup-autoscan").checked;
      state.sound = $("setup-sound").checked;
      saveConfig();
      await enterKioskView(check.data);
    } catch (err) {
      errEl.textContent = `Gagal menghubungi server: ${err.message}`;
      errEl.classList.remove("hidden");
    } finally {
      btn.disabled = false;
      btn.textContent = "Aktifkan Mode Kiosk";
    }
  }

  function toggleFullscreen() {
    if (!document.fullscreenElement) {
      document.documentElement.requestFullscreen?.().catch(() => {});
    } else {
      document.exitFullscreen?.().catch(() => {});
    }
  }

  // ==================== INIT ====================
  async function init() {
    if (!window.isSecureContext) {
      $("https-warning").classList.remove("hidden");
    }

    startClock();
    setInterval(refreshHealthPill, 30000);

    $("form-kiosk-setup").addEventListener("submit", handleSetupSubmit);
    $("btn-open-settings").addEventListener("click", () => showSetupView());
    $("btn-fullscreen").addEventListener("click", toggleFullscreen);
    $("btn-retry-cam").addEventListener("click", startCamera);
    $("btn-scan-now").addEventListener("click", () => performScan(true));

    document.querySelectorAll(".mode-btn").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.mode = btn.dataset.mode;
        syncModeButtons();
        saveConfig();
      });
    });

    $("btn-toggle-autoscan").addEventListener("click", () => {
      state.autoScan = !state.autoScan;
      syncToggleButtons();
      saveConfig();
      if (!state.busy) {
        setStageState("idle", state.autoScan ? "Auto-Scan aktif — hadapkan wajah ke kamera" : "Auto-Scan mati — tekan 'Absen Sekarang'");
      }
    });

    $("btn-toggle-sound").addEventListener("click", () => {
      state.sound = !state.sound;
      syncToggleButtons();
      saveConfig();
      if (state.sound) playTone("ok");
    });

    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible" && !$("view-kiosk").classList.contains("hidden")) {
        requestWakeLock();
      }
    });

    // Jika perangkat ini sudah pernah dikonfigurasi, verifikasi kunci lalu langsung masuk Kiosk
    if (loadConfig()) {
      try {
        const check = await checkKioskStatus(state.apiKey);
        if (check.ok) {
          await enterKioskView(check.data);
          return;
        }
        showSetupView(`Konfigurasi Kiosk perlu diperbarui (${check.data.message || check.status}).`);
      } catch {
        showSetupView("Tidak dapat terhubung ke server. Pastikan koneksi aktif lalu coba lagi.");
      }
    } else {
      showSetupView();
    }
  }

  document.addEventListener("DOMContentLoaded", init);
})();
