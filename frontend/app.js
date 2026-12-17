(() => {
  "use strict";

  const STORAGE_KEY = "absen_engine_session_v1";

  const state = {
    token: null,
    user: null,
    verifyStream: null,
    enrollStream: null,
    enrollBlob: null,
    gps: null, // { lat, lng, accuracy }
    inspectedUserId: null,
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

  function showAlert(el, type, text) {
    el.textContent = text;
    el.className = `alert alert-${type}`;
    el.classList.remove("hidden");
  }

  function hideEl(el) {
    el.classList.add("hidden");
  }

  function statusPillClass(status) {
    const s = String(status || "").toUpperCase();
    if (["MATCH", "ENROLLED", "SUCCESS", "UPDATED", "CREATED", "ON_TIME", "NORMAL", "UP"].includes(s)) {
      return "pill-ok";
    }
    if (["COOLDOWN", "LATE", "EARLY_LEAVE", "DEACTIVATED"].includes(s)) {
      return "pill-warn";
    }
    if (["UNKNOWN", "CHECK_IN", "CHECK_OUT", "ENROLL", "IDENTIFY"].includes(s)) {
      return "pill-info";
    }
    return "pill-err";
  }

  function formatTimestamp(isoStr) {
    if (!isoStr) return "-";
    try {
      const d = new Date(isoStr);
      return d.toLocaleString("id-ID", {
        day: "2-digit",
        month: "short",
        year: "numeric",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
      });
    } catch {
      return isoStr;
    }
  }

  function getDeviceLabel() {
    const ua = navigator.userAgent || "Browser";
    if (/Android/i.test(ua)) return "Android Browser";
    if (/iPhone|iPad/i.test(ua)) return "iOS Safari/Browser";
    if (/Linux/i.test(ua)) return "Linux Browser";
    if (/Windows/i.test(ua)) return "Windows Browser";
    if (/Mac/i.test(ua)) return "macOS Browser";
    return ua.slice(0, 48);
  }

  // ==================== SESSION & API CLIENT ====================
  function saveSession(token, user) {
    state.token = token;
    state.user = user;
    try {
      localStorage.setItem(STORAGE_KEY, JSON.stringify({ token, user }));
    } catch {
      // Ignore storage quota errors
    }
  }

  function loadSession() {
    try {
      const raw = localStorage.getItem(STORAGE_KEY);
      if (!raw) return false;
      const parsed = JSON.parse(raw);
      if (parsed && parsed.token && parsed.user) {
        state.token = parsed.token;
        state.user = parsed.user;
        return true;
      }
    } catch {
      // Ignore corrupted storage
    }
    return false;
  }

  function clearSession(reasonMsg) {
    stopStream("verify");
    stopStream("enroll");
    state.token = null;
    state.user = null;
    try {
      localStorage.removeItem(STORAGE_KEY);
    } catch {
      // Ignore
    }
    renderAuthView();
    if (reasonMsg) {
      showAlert($("login-error"), "warn", reasonMsg);
    }
  }

  async function apiFetch(path, options = {}) {
    const headers = new Headers(options.headers || {});
    if (state.token) {
      headers.set("Authorization", `Bearer ${state.token}`);
    }
    const resp = await fetch(path, { ...options, headers });
    let data = {};
    try {
      data = await resp.json();
    } catch {
      data = { status: "HTTP_ERROR", message: `HTTP ${resp.status} ${resp.statusText}` };
    }

    if (resp.status === 401 && state.token && !path.includes("/auth/login")) {
      clearSession("Sesi login berakhir atau token tidak valid. Silakan masuk kembali.");
    }
    return { status: resp.status, ok: resp.ok, data };
  }

  // ==================== HEALTH & CLOCK ====================
  async function checkHealth() {
    const pill = $("health-pill");
    try {
      const resp = await fetch("/health");
      const data = await resp.json();
      if (resp.ok && data.status === "UP") {
        pill.textContent = "SYSTEM UP";
        pill.className = "pill pill-ok";
      } else {
        pill.textContent = data.status || `HTTP ${resp.status}`;
        pill.className = "pill pill-warn";
      }
    } catch {
      pill.textContent = "OFFLINE";
      pill.className = "pill pill-err";
    }
  }

  function startClock() {
    const update = () => {
      const now = new Date();
      // Hitung WIB (UTC+7) secara konsisten tanpa tergantung timezone lokal browser
      const wibMs = now.getTime() + (now.getTimezoneOffset() + 420) * 60000;
      const wib = new Date(wibMs);
      const pad = (n) => String(n).padStart(2, "0");
      $("live-clock").textContent = `${pad(wib.getHours())}:${pad(wib.getMinutes())}:${pad(wib.getSeconds())}`;
    };
    update();
    setInterval(update, 1000);
  }

  // ==================== CAMERA & SNAPSHOT ====================
  async function startStream(target) {
    if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
      throw new Error("Kamera tidak tersedia. Pastikan mengakses via HTTPS dan beri izin kamera.");
    }
    // Matikan stream lain terlebih dahulu agar tidak bentrok di HP
    stopStream(target === "verify" ? "enroll" : "verify");
    stopStream(target);

    const stream = await navigator.mediaDevices.getUserMedia({
      video: { facingMode: "user", width: { ideal: 640 }, height: { ideal: 480 } },
      audio: false,
    });

    if (target === "verify") {
      state.verifyStream = stream;
      const vid = $("verify-video");
      vid.srcObject = stream;
      vid.parentElement.classList.add("active");
      $("btn-toggle-cam").textContent = "Matikan Kamera";
    } else {
      state.enrollStream = stream;
      const vid = $("enroll-video");
      vid.srcObject = stream;
      $("enroll-cam-wrap").classList.remove("hidden");
      $("enroll-cam-wrap").classList.add("active");
      $("enroll-cam-actions").classList.remove("hidden");
    }
  }

  function stopStream(target) {
    if (target === "verify" && state.verifyStream) {
      state.verifyStream.getTracks().forEach((t) => t.stop());
      state.verifyStream = null;
      const vid = $("verify-video");
      vid.srcObject = null;
      vid.parentElement.classList.remove("active");
      $("btn-toggle-cam").textContent = "Nyalakan Kamera";
    }
    if (target === "enroll" && state.enrollStream) {
      state.enrollStream.getTracks().forEach((t) => t.stop());
      state.enrollStream = null;
      const vid = $("enroll-video");
      vid.srcObject = null;
      $("enroll-cam-wrap").classList.remove("active");
      $("enroll-cam-wrap").classList.add("hidden");
      $("enroll-cam-actions").classList.add("hidden");
    }
  }

  function captureVideoToBlob(videoEl, maxWidth = 640) {
    return new Promise((resolve, reject) => {
      const vw = videoEl.videoWidth;
      const vh = videoEl.videoHeight;
      if (!vw || !vh) {
        reject(new Error("Kamera belum siap, tunggu sebentar lalu coba lagi."));
        return;
      }
      const scale = vw > maxWidth ? maxWidth / vw : 1;
      const canvas = $("capture-canvas");
      canvas.width = Math.round(vw * scale);
      canvas.height = Math.round(vh * scale);
      const ctx = canvas.getContext("2d");
      ctx.drawImage(videoEl, 0, 0, canvas.width, canvas.height);
      canvas.toBlob(
        (blob) => (blob ? resolve(blob) : reject(new Error("Gagal mengambil snapshot dari kamera"))),
        "image/jpeg",
        0.88
      );
    });
  }

  // ==================== GPS ====================
  function refreshGPS() {
    const gpsText = $("gps-text");
    const gpsAcc = $("gps-acc");
    if (!navigator.geolocation) {
      gpsText.textContent = "Browser tidak mendukung GPS";
      return;
    }
    gpsText.textContent = "Mengambil lokasi...";
    gpsAcc.textContent = "";

    navigator.geolocation.getCurrentPosition(
      (pos) => {
        state.gps = {
          lat: pos.coords.latitude,
          lng: pos.coords.longitude,
          accuracy: Math.round(pos.coords.accuracy),
        };
        gpsText.textContent = `${state.gps.lat.toFixed(6)}, ${state.gps.lng.toFixed(6)}`;
        gpsText.className = "";
        gpsAcc.textContent = `Akurasi ±${state.gps.accuracy} meter`;
      },
      (err) => {
        state.gps = null;
        gpsText.textContent = `Gagal ambil GPS (${err.message})`;
        gpsText.className = "muted";
        gpsAcc.textContent = "Jika geofencing aktif, izinkan akses lokasi di browser.";
      },
      { enableHighAccuracy: true, timeout: 10000, maximumAge: 15000 }
    );
  }

  // ==================== VIEWS & TABS ====================
  function renderAuthView() {
    const loggedIn = Boolean(state.token && state.user);
    $("view-login").classList.toggle("hidden", loggedIn);
    $("view-app").classList.toggle("hidden", !loggedIn);
    $("btn-logout").classList.toggle("hidden", !loggedIn);

    if (loggedIn) {
      $("user-name").textContent = state.user.full_name || state.user.user_id;
      $("user-id").textContent = state.user.user_id;
      const roleEl = $("user-role");
      roleEl.textContent = state.user.role;
      roleEl.className = `pill ${state.user.role === "ADMIN" ? "pill-warn" : "pill-info"}`;

      const isAdmin = String(state.user.role).toUpperCase() === "ADMIN";
      $("tab-btn-admin").classList.toggle("hidden", !isAdmin);

      switchTab("absen");
      refreshGPS();
    }
  }

  function switchTab(tabName) {
    document.querySelectorAll(".tab").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.tab === tabName);
    });
    document.querySelectorAll(".tab-panel").forEach((panel) => {
      panel.classList.toggle("hidden", panel.id !== `tab-${tabName}`);
    });

    if (tabName !== "absen") stopStream("verify");
    if (tabName !== "admin") stopStream("enroll");

    if (tabName === "mylogs") loadMyLogs();
    if (tabName === "admin") loadAllLogs();
  }

  // ==================== LOGIN ====================
  async function handleLoginSubmit(e) {
    e.preventDefault();
    const errEl = $("login-error");
    hideEl(errEl);

    const btn = $("btn-login");
    btn.disabled = true;
    btn.textContent = "Memeriksa...";

    try {
      const userId = $("login-userid").value.trim();
      const password = $("login-password").value;

      const res = await apiFetch("/api/v1/auth/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user_id: userId, password }),
      });

      if (!res.ok || !res.data.access_token) {
        showAlert(errEl, "err", res.data.message || "Login gagal. Periksa NIP & password.");
        return;
      }

      saveSession(res.data.access_token, res.data.user);
      $("form-login").reset();
      renderAuthView();
    } catch (err) {
      showAlert(errEl, "err", `Koneksi gagal: ${err.message}`);
    } finally {
      btn.disabled = false;
      btn.textContent = "Masuk";
    }
  }

  // ==================== VERIFY (CHECK-IN / CHECK-OUT) ====================
  async function submitAttendance(checkType) {
    const btnIn = $("btn-checkin");
    const btnOut = $("btn-checkout");
    const resCard = $("verify-result");

    btnIn.disabled = true;
    btnOut.disabled = true;
    const activeBtn = checkType === "CHECK_IN" ? btnIn : btnOut;
    const origText = activeBtn.textContent;
    activeBtn.textContent = "Memverifikasi...";

    try {
      if (!state.verifyStream) {
        throw new Error("Nyalakan kamera terlebih dahulu untuk melakukan absensi.");
      }
      const imageBlob = await captureVideoToBlob($("verify-video"), 640);

      const fd = new FormData();
      fd.append("image", imageBlob, "selfie.jpg");
      fd.append("check_type", checkType);
      fd.append("device_info", getDeviceLabel());
      if (state.gps) {
        fd.append("latitude", String(state.gps.lat));
        fd.append("longitude", String(state.gps.lng));
      }

      const t0 = performance.now();
      const res = await apiFetch("/api/v1/verify", { method: "POST", body: fd });
      const clientMs = Math.round(performance.now() - t0);

      renderVerifyResult(res.status, res.data, clientMs);
      resCard.classList.remove("hidden");
      resCard.scrollIntoView({ behavior: "smooth", block: "nearest" });
    } catch (err) {
      renderVerifyResult(0, { status: "CLIENT_ERROR", message: err.message }, 0);
      resCard.classList.remove("hidden");
    } finally {
      btnIn.disabled = false;
      btnOut.disabled = false;
      activeBtn.textContent = origText;
    }
  }

  function renderVerifyResult(httpStatus, data, clientMs) {
    const badge = $("res-badge");
    const st = data.status || `HTTP_${httpStatus}`;
    badge.textContent = st;
    badge.className = `pill ${statusPillClass(st)}`;

    const latParts = [];
    if (data.engine_latency_ms != null) latParts.push(`AI: ${data.engine_latency_ms} ms`);
    if (clientMs > 0) latParts.push(`Total: ${clientMs} ms`);
    $("res-latency").textContent = latParts.join(" · ");

    $("res-message").textContent = data.message || "-";

    const metrics = [];
    if (data.similarity_score != null) {
      metrics.push({ label: "Similarity", value: `${(data.similarity_score * 100).toFixed(1)}% (${data.similarity_score})` });
    }
    if (data.attendance_eval && data.attendance_eval.punctuality) {
      const ev = data.attendance_eval;
      const extra = ev.diff_minutes > 0 ? ` (${ev.diff_minutes} mnt)` : "";
      metrics.push({ label: "Ketepatan Waktu", value: `${ev.punctuality}${extra}` });
    }
    if (data.distance_meters != null) {
      metrics.push({ label: "Jarak Kantor", value: `${data.distance_meters} m` });
    }
    if (data.det_score != null && data.det_score > 0) {
      metrics.push({ label: "Det Score", value: Number(data.det_score).toFixed(3) });
    }
    if (data.worker_id) {
      metrics.push({ label: "Worker", value: data.worker_id });
    }

    const grid = $("res-metrics");
    grid.innerHTML = metrics
      .map(
        (m) => `
        <div class="metric-item">
          <div class="metric-label">${escapeHtml(m.label)}</div>
          <div class="metric-value">${escapeHtml(m.value)}</div>
        </div>`
      )
      .join("");
  }

  // ==================== LOGS RENDERER ====================
  function renderLogs(containerEl, logs, showUserId) {
    if (!logs || logs.length === 0) {
      containerEl.innerHTML = `<p class="muted">Belum ada catatan log absensi.</p>`;
      return;
    }

    containerEl.innerHTML = logs
      .map((log) => {
        const meta = typeof log.extra_meta === "object" && log.extra_meta ? log.extra_meta : {};
        const pills = [
          `<span class="pill ${statusPillClass(log.status)}">${escapeHtml(log.status)}</span>`,
          `<span class="pill pill-info">${escapeHtml(log.action)}</span>`,
        ];
        if (meta.punctuality) {
          pills.push(`<span class="pill ${statusPillClass(meta.punctuality)}">${escapeHtml(meta.punctuality)}</span>`);
        }

        const details = [];
        if (showUserId) details.push(`<strong>${escapeHtml(log.user_id)}</strong>`);
        if (log.similarity_score != null) details.push(`Sim: ${Number(log.similarity_score).toFixed(4)}`);
        if (meta.distance_meters != null) details.push(`Jarak: ${meta.distance_meters} m`);
        if (meta.conflict_user_id) details.push(`Konflik: ${escapeHtml(meta.conflict_user_id)}`);
        if (log.latency_ms != null) details.push(`${log.latency_ms} ms`);
        if (log.device_info) details.push(escapeHtml(log.device_info));

        return `
          <div class="log-item">
            <div class="log-top">
              <div>${pills.join(" ")}</div>
              <span class="muted xsmall">${escapeHtml(formatTimestamp(log.created_at))}</span>
            </div>
            <div class="log-meta">${details.map((d) => `<span>${d}</span>`).join("")}</div>
          </div>`;
      })
      .join("");
  }

  async function loadMyLogs() {
    const container = $("mylogs-container");
    container.innerHTML = `<p class="muted">Memuat riwayat...</p>`;
    try {
      const res = await apiFetch("/api/v1/logs/me?limit=50");
      if (!res.ok) {
        container.innerHTML = `<p class="muted">Gagal memuat log: ${escapeHtml(res.data.message)}</p>`;
        return;
      }
      renderLogs(container, res.data.logs, false);
    } catch (err) {
      container.innerHTML = `<p class="muted">Error: ${escapeHtml(err.message)}</p>`;
    }
  }

  // ==================== ADMIN FUNCTIONS ====================
  async function handleCreateUser(e) {
    e.preventDefault();
    const out = $("cu-result");
    hideEl(out);

    const payload = {
      user_id: $("cu-userid").value.trim(),
      full_name: $("cu-fullname").value.trim(),
      password: $("cu-password").value,
      role: $("cu-role").value,
    };

    if (payload.role === "ADMIN") {
      const confirmed = window.confirm(
        `Anda memilih role ADMIN untuk '${payload.user_id}'.\nAkun ADMIN memiliki akses penuh ke pendaftaran wajah dan seluruh audit log.\n\nLanjutkan membuat akun ADMIN?`
      );
      if (!confirmed) return;
    }

    try {
      const res = await apiFetch("/api/v1/admin/users", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (res.ok) {
        showAlert(out, "ok", `Akun ${payload.user_id} (${payload.role}) berhasil dibuat! Anda bisa langsung mendaftarkan wajahnya di form bawah.`);
        // Pre-fill form enroll agar alur admin mulus
        $("en-userid").value = payload.user_id;
        $("en-fullname").value = payload.full_name;
        $("form-create-user").reset();
      } else {
        showAlert(out, "err", `${res.data.status || res.status}: ${res.data.message || "Gagal membuat akun"}`);
      }
    } catch (err) {
      showAlert(out, "err", `Error: ${err.message}`);
    }
  }

  function setEnrollPreview(blob, label) {
    state.enrollBlob = blob;
    const url = URL.createObjectURL(blob);
    $("en-preview-img").src = url;
    $("en-preview-label").textContent = `${label} (${Math.round(blob.size / 1024)} KB)`;
    $("en-preview-wrap").classList.remove("hidden");
  }

  async function handleEnrollSubmit(e) {
    e.preventDefault();
    const out = $("en-result");
    hideEl(out);

    const btn = $("btn-enroll-submit");
    btn.disabled = true;
    btn.textContent = "Mendaftarkan...";

    try {
      let blob = state.enrollBlob;
      const fileEl = $("en-file");
      if (!blob && fileEl.files && fileEl.files.length > 0) {
        blob = fileEl.files[0];
      }
      if (!blob) {
        showAlert(out, "warn", "Pilih 1 file foto wajah atau ambil snapshot dari kamera terlebih dahulu.");
        return;
      }

      const fd = new FormData();
      fd.append("user_id", $("en-userid").value.trim());
      fd.append("full_name", $("en-fullname").value.trim());
      fd.append("overwrite", String($("en-overwrite").checked));
      fd.append("check_duplicate", String($("en-checkdup").checked));
      fd.append("image", blob, "enroll.jpg");

      const res = await apiFetch("/api/v1/enroll", { method: "POST", body: fd });
      if (res.ok) {
        showAlert(
          out,
          "ok",
          `Berhasil! ${res.data.message} (det_score=${res.data.det_score}, latency=${res.data.latency_ms} ms)`
        );
        state.enrollBlob = null;
        $("en-file").value = "";
        hideEl($("en-preview-wrap"));
        loadAllLogs();
      } else {
        let msg = `${res.data.status || res.status}: ${res.data.message || "Gagal enroll"}`;
        if (res.data.conflict_user_id) {
          msg += ` | Konflik dengan: ${res.data.conflict_user_id} (sim=${res.data.similarity_score})`;
        }
        showAlert(out, "err", msg);
      }
    } catch (err) {
      showAlert(out, "err", `Error: ${err.message}`);
    } finally {
      btn.disabled = false;
      btn.textContent = "Simpan Wajah (Enroll)";
    }
  }

  async function handleProfileCheck() {
    const uid = $("prof-userid").value.trim();
    const out = $("prof-result");
    const acts = $("prof-actions");
    hideEl(acts);
    if (!uid) {
      showAlert(out, "warn", "Masukkan User ID yang ingin dicek.");
      return;
    }

    try {
      const res = await apiFetch(`/api/v1/profiles/${encodeURIComponent(uid)}`);
      if (res.ok && res.data.exists && res.data.profile) {
        const p = res.data.profile;
        state.inspectedUserId = p.user_id;
        showAlert(
          out,
          p.is_active ? "ok" : "warn",
          `User: ${p.user_id} (${p.full_name || "-"}) | Status: ${p.is_active ? "AKTIF" : "NON-AKTIF"} | Diperbarui: ${formatTimestamp(p.updated_at)}`
        );
        acts.classList.remove("hidden");
      } else {
        state.inspectedUserId = null;
        showAlert(out, "err", `Profil wajah untuk '${uid}' tidak ditemukan.`);
      }
    } catch (err) {
      showAlert(out, "err", `Error: ${err.message}`);
    }
  }

  async function handleProfileDelete(hard) {
    const uid = state.inspectedUserId;
    if (!uid) return;
    const confirmMsg = hard
      ? `Hapus PERMANEN profil wajah '${uid}' dari database?`
      : `Nonaktifkan profil wajah '${uid}' (soft delete)?`;
    if (!window.confirm(confirmMsg)) return;

    const out = $("prof-result");
    try {
      const res = await apiFetch(
        `/api/v1/profiles/${encodeURIComponent(uid)}${hard ? "?hard=true" : ""}`,
        { method: "DELETE" }
      );
      if (res.ok) {
        showAlert(out, "ok", `Berhasil: ${uid} -> ${res.data.status}`);
        hideEl($("prof-actions"));
      } else {
        showAlert(out, "err", `Gagal: ${res.data.message || res.status}`);
      }
    } catch (err) {
      showAlert(out, "err", `Error: ${err.message}`);
    }
  }

  async function loadAllLogs() {
    const container = $("alllogs-container");
    container.innerHTML = `<p class="muted">Memuat audit log...</p>`;
    const uid = $("alllogs-filter-uid").value.trim();
    const limit = $("alllogs-limit").value;
    const params = new URLSearchParams({ limit });
    if (uid) params.set("user_id", uid);

    try {
      const res = await apiFetch(`/api/v1/logs?${params.toString()}`);
      if (!res.ok) {
        container.innerHTML = `<p class="muted">Gagal memuat log: ${escapeHtml(res.data.message)}</p>`;
        return;
      }
      renderLogs(container, res.data.logs, true);
    } catch (err) {
      container.innerHTML = `<p class="muted">Error: ${escapeHtml(err.message)}</p>`;
    }
  }

  function initReportDates() {
    const now = new Date();
    const wib = new Date(now.getTime() + (now.getTimezoneOffset() + 420) * 60000);
    const pad = (n) => String(n).padStart(2, "0");
    const y = wib.getFullYear();
    const m = pad(wib.getMonth() + 1);
    const d = pad(wib.getDate());
    $("rep-from").value = `${y}-${m}-01`;
    $("rep-to").value = `${y}-${m}-${d}`;
  }

  async function handleExportReport(e) {
    e.preventDefault();
    const out = $("rep-result");
    hideEl(out);

    const from = $("rep-from").value.trim();
    const to = $("rep-to").value.trim();
    const uid = $("rep-userid").value.trim();

    if (!from || !to) {
      showAlert(out, "warn", "Pilih rentang tanggal terlebih dahulu.");
      return;
    }
    if (from > to) {
      showAlert(out, "err", "Tanggal awal tidak boleh lebih besar dari tanggal akhir.");
      return;
    }

    const btn = $("btn-export-xlsx");
    btn.disabled = true;
    btn.textContent = "Menyiapkan Excel...";

    try {
      const params = new URLSearchParams({ from, to });
      if (uid) params.set("user_id", uid);

      const resp = await fetch(`/api/v1/reports/export?${params.toString()}`, {
        headers: state.token ? { Authorization: `Bearer ${state.token}` } : {},
      });

      if (resp.status === 401 && state.token) {
        clearSession("Sesi login berakhir atau token tidak valid. Silakan masuk kembali.");
        return;
      }

      if (!resp.ok) {
        let msg = `HTTP ${resp.status}`;
        try {
          const errJson = await resp.json();
          msg = `${errJson.status || resp.status}: ${errJson.message || msg}`;
        } catch {
          // Ignore non-JSON error
        }
        showAlert(out, "err", `Gagal export laporan: ${msg}`);
        return;
      }

      const blob = await resp.blob();
      const cd = resp.headers.get("Content-Disposition") || "";
      const match = cd.match(/filename="([^"]+)"/i);
      const filename = match ? match[1] : `laporan_absensi_${from}_sd_${to}.xlsx`;
      const rowCount = resp.headers.get("X-Report-Row-Count") || "0";

      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);

      showAlert(out, "ok", `Berhasil mengunduh ${filename} (${rowCount} log diproses).`);
    } catch (err) {
      showAlert(out, "err", `Error: ${err.message}`);
    } finally {
      btn.disabled = false;
      btn.textContent = "Download Laporan (.xlsx)";
    }
  }

  // ==================== EVENT BINDINGS & INIT ====================
  function init() {
    if (!window.isSecureContext) {
      $("https-warning").classList.remove("hidden");
    }

    startClock();
    checkHealth();
    setInterval(checkHealth, 30000);

    $("form-login").addEventListener("submit", handleLoginSubmit);
    $("btn-logout").addEventListener("click", () => clearSession());

    document.querySelectorAll(".tab").forEach((btn) => {
      btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    });

    $("btn-toggle-cam").addEventListener("click", async () => {
      if (state.verifyStream) {
        stopStream("verify");
      } else {
        try {
          await startStream("verify");
        } catch (err) {
          alert(err.message);
        }
      }
    });

    $("btn-refresh-gps").addEventListener("click", refreshGPS);
    $("btn-checkin").addEventListener("click", () => submitAttendance("CHECK_IN"));
    $("btn-checkout").addEventListener("click", () => submitAttendance("CHECK_OUT"));
    $("btn-refresh-mylogs").addEventListener("click", loadMyLogs);

    // Admin bindings
    $("form-create-user").addEventListener("submit", handleCreateUser);
    $("form-enroll").addEventListener("submit", handleEnrollSubmit);
    $("en-file").addEventListener("change", (e) => {
      const f = e.target.files && e.target.files[0];
      if (f) setEnrollPreview(f, f.name);
    });
    $("btn-enroll-cam").addEventListener("click", async () => {
      try {
        await startStream("enroll");
      } catch (err) {
        alert(err.message);
      }
    });
    $("btn-enroll-snap").addEventListener("click", async () => {
      try {
        const blob = await captureVideoToBlob($("enroll-video"), 640);
        setEnrollPreview(blob, "Snapshot Kamera");
        stopStream("enroll");
      } catch (err) {
        alert(err.message);
      }
    });
    $("btn-enroll-stop").addEventListener("click", () => stopStream("enroll"));

    $("btn-prof-check").addEventListener("click", handleProfileCheck);
    $("btn-prof-deactivate").addEventListener("click", () => handleProfileDelete(false));
    $("btn-prof-delete").addEventListener("click", () => handleProfileDelete(true));

    $("btn-refresh-alllogs").addEventListener("click", loadAllLogs);
    $("btn-alllogs-search").addEventListener("click", loadAllLogs);
    $("form-export-report").addEventListener("submit", handleExportReport);
    initReportDates();

    loadSession();
    renderAuthView();
  }

  document.addEventListener("DOMContentLoaded", init);
})();
