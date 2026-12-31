(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const ACTIVE = new Set(["queued", "resolving", "downloading", "merging"]);
  const STATUS_LABELS = {
    queued: "排队中",
    resolving: "解析中",
    downloading: "下载中",
    merging: "合并中",
    completed: "已完成",
    failed: "失败",
    canceled: "已取消",
  };

  let stateSeq = 0;
  let proxyTest = null;
  const state = {
    version: "",
    settings: { proxy: "", segment_concurrency: 8, max_concurrent_downloads: 1, media_proxy_mode: "auto" },
    tasks: [],
    downloadDir: "",
    authEnabled: false,
    authSetupRequired: false,
    authUsername: "",
    filter: "active",
    probe: null,
    lastStateJSON: "",
  };

  const els = {
    connection: $("connection-state"),
    version: $("version"),
    settingsButton: $("settings-button"),
    settingsDialog: $("settings-dialog"),
    settingsForm: $("settings-form"),
    settingsClose: $("settings-close"),
    settingsReset: $("settings-reset"),
    settingsSave: $("settings-save"),
    settingsError: $("settings-error"),
    settingsNote: $("settings-note"),
    proxyInput: $("proxy-input"),
    proxyTest: $("proxy-test"),
    proxyTestStatus: $("proxy-test-status"),
    mediaModeSelect: $("media-mode-select"),
    segmentsInput: $("segments-input"),
    maxDownloadsInput: $("max-downloads-input"),
    probeForm: $("probe-form"),
    urlInput: $("url-input"),
    probeButton: $("probe-button"),
    probeError: $("probe-error"),
    probeResult: $("probe-result"),
    probeTitle: $("probe-title"),
    probeMeta: $("probe-meta"),
    probeQualityCount: $("probe-quality-count"),
    qualitySelect: $("quality-select"),
    downloadButton: $("download-button"),
    tabs: Array.from(document.querySelectorAll(".tab")),
    activeCount: $("active-count"),
    historyCount: $("history-count"),
    emptyState: $("empty-state"),
    taskList: $("task-list"),
    downloadDir: $("download-dir"),
    authState: $("auth-state"),
    toastHost: $("toast-host"),
    bootScreen: $("boot-screen"),
    loginView: $("login-view"),
    loginForm: $("login-form"),
    loginUsername: $("login-username"),
    loginPassword: $("login-password"),
    loginSubmit: $("login-submit"),
    loginError: $("login-error"),
    passwordToggle: $("password-toggle"),
    appShell: $("app-shell"),
    logoutButton: $("logout-button"),
    loginHeadingTitle: $("login-heading-title"),
    loginHeadingDesc: $("login-heading-desc"),
    authSettings: $("auth-settings"),
    authSettingsSave: $("auth-settings-save"),
    authUsernameInput: $("auth-username-input"),
    authPasswordInput: $("auth-password-input"),
  };

  async function request(path, options = {}) {
    const init = {
      method: options.method || "GET",
      cache: "no-store",
      credentials: "same-origin",
      signal: options.signal,
      headers: {},
    };
    if (options.body !== undefined) {
      init.headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(options.body);
    }
    const response = await fetch(path, init);
    const contentType = response.headers.get("content-type") || "";
    let data = null;
    if (contentType.includes("application/json")) {
      data = await response.json();
    } else {
      const text = await response.text();
      if (text) {
        data = { error: text };
      }
    }
    if (!response.ok) {
      const message = (data && data.error) || `请求失败（HTTP ${response.status}）`;
      const error = new Error(message);
      error.status = response.status;
      throw error;
    }
    return data;
  }

  function setConnection(online) {
    els.connection.classList.toggle("offline", !online);
    els.connection.textContent = online ? "已连接" : "连接中断";
  }

  async function loadState() {
    const seq = ++stateSeq;
    try {
      const data = await request("/api/state");
      if (seq !== stateSeq) {
        return;
      }
      state.version = data.version || "";
      state.settings = data.settings || state.settings;
      state.tasks = Array.isArray(data.tasks) ? data.tasks : [];
      state.downloadDir = data.download_dir || "";
      state.authEnabled = Boolean(data.auth_enabled);
      state.authUsername = data.auth_username || "";
      const encoded = JSON.stringify(data);
      if (encoded !== state.lastStateJSON) {
        state.lastStateJSON = encoded;
        renderAll();
      }
      setConnection(true);
    } catch (err) {
      if (seq !== stateSeq) {
        return;
      }
      if (err.status === 401) {
        showLogin(false);
        return;
      }
      setConnection(false);
    }
  }

  function renderAll() {
    els.version.textContent = state.version ? `v${state.version.replace(/^v/i, "")}` : "";
    els.downloadDir.textContent = state.downloadDir || "-";
    els.authState.textContent = state.authEnabled
      ? "已启用登录保护"
      : "未启用登录，建议仅在内网使用";
    els.logoutButton.hidden = !state.authEnabled;
    renderTasks();
  }

  function updateCounts() {
    let active = 0;
    let history = 0;
    for (const task of state.tasks) {
      if (ACTIVE.has(task.status)) {
        active++;
      } else {
        history++;
      }
    }
    els.activeCount.textContent = String(active);
    els.historyCount.textContent = String(history);
  }

  function renderTasks() {
    updateCounts();
    const tasks = state.tasks
      .filter((task) => (state.filter === "active" ? ACTIVE.has(task.status) : !ACTIVE.has(task.status)))
      .sort((a, b) => {
        if (state.filter === "active") {
          return dateValue(a.created_at) - dateValue(b.created_at);
        }
        const left = dateValue(a.finished_at) || dateValue(a.created_at);
        const right = dateValue(b.finished_at) || dateValue(b.created_at);
        return right - left;
      });

    els.taskList.replaceChildren();
    if (tasks.length === 0) {
      els.emptyState.hidden = false;
      els.emptyState.textContent = state.filter === "active" ? "暂无进行中的任务" : "暂无历史任务";
      return;
    }
    els.emptyState.hidden = true;
    const fragment = document.createDocumentFragment();
    for (const task of tasks) {
      fragment.appendChild(renderTask(task));
    }
    els.taskList.appendChild(fragment);
  }

  function make(tag, className, text) {
    const el = document.createElement(tag);
    if (className) {
      el.className = className;
    }
    if (text !== undefined) {
      el.textContent = text;
    }
    return el;
  }

  function makeButton(label, className, onClick) {
    const button = make("button", className, label);
    button.type = "button";
    button.addEventListener("click", onClick);
    return button;
  }

  function renderTask(task) {
    const card = make("article", "task-card");
    card.dataset.status = task.status;

    const top = make("div", "task-top");
    const title = make(
      "h3",
      task.title ? "task-title" : "task-title subtle",
      task.title || task.url || "解析中…"
    );
    title.title = task.title || task.url || "";
    top.appendChild(title);

    const badges = make("div", "task-badges");
    if (task.height > 0) {
      badges.appendChild(make("span", "badge", `${task.height}p`));
    } else if (task.quality === "best") {
      badges.appendChild(make("span", "badge", "自动画质"));
    } else if (task.quality) {
      badges.appendChild(make("span", "badge", task.quality));
    }
    if (task.partial) {
      badges.appendChild(make("span", "badge partial", "片段"));
    }
    badges.appendChild(
      make("span", `badge status-${task.status}`, STATUS_LABELS[task.status] || task.status)
    );
    top.appendChild(badges);
    card.appendChild(top);

    const metaParts = [];
    if (task.video_id) {
      metaParts.push(task.video_id);
    }
    if (task.duration > 0) {
      metaParts.push(formatClock(task.duration));
    }
    if (task.created_at) {
      metaParts.push(formatDate(task.created_at));
    }
    if (metaParts.length > 0) {
      card.appendChild(make("p", "task-meta", metaParts.join(" · ")));
    }

    const progressLine = make("div", "progress-line");
    const progress = document.createElement("progress");
    progress.max = 100;
    progress.value = Math.max(0, Math.min(100, Number(task.percent) || 0));
    progressLine.appendChild(progress);
    progressLine.appendChild(make("span", "percent", `${(Number(task.percent) || 0).toFixed(1)}%`));
    card.appendChild(progressLine);

    const detail = detailText(task);
    if (detail) {
      card.appendChild(make("div", "task-detail", detail));
    }
    if (task.error) {
      card.appendChild(make("div", "task-error", `错误：${task.error}`));
    }

    if (task.status === "completed" && task.file_name) {
      const fileRow = make("div", "task-file");
      fileRow.appendChild(make("span", "task-file-name", task.file_name));
      fileRow.appendChild(make("span", "task-file-size", formatBytes(task.file_size || 0)));
      const link = make("a", "button small", "下载");
      link.href = `/api/tasks/${encodeURIComponent(task.id)}/file`;
      link.download = task.file_name;
      fileRow.appendChild(link);
      card.appendChild(fileRow);
    }

    const actions = make("div", "task-actions");
    if (ACTIVE.has(task.status)) {
      actions.appendChild(
        makeButton("取消", "button small", (event) => {
          event.currentTarget.disabled = true;
          runTaskAction(`/api/tasks/${encodeURIComponent(task.id)}/cancel`, "取消", "POST");
        })
      );
    } else if (task.status === "failed" || task.status === "canceled") {
      actions.appendChild(
        makeButton("重试", "button small primary", (event) => {
          event.currentTarget.disabled = true;
          runTaskAction(`/api/tasks/${encodeURIComponent(task.id)}/retry`, "重试", "POST");
        })
      );
      actions.appendChild(
        makeButton("删除记录", "button small danger", (event) => {
          event.currentTarget.disabled = true;
          deleteTask(task.id, false);
        })
      );
    } else if (task.status === "completed") {
      actions.appendChild(
        makeButton("删除记录", "button small danger", (event) => {
          event.currentTarget.disabled = true;
          deleteTask(task.id, false);
        })
      );
      actions.appendChild(
        makeButton("删除文件", "button small danger", (event) => {
          if (!window.confirm("删除任务记录并删除已下载的文件？")) {
            return;
          }
          event.currentTarget.disabled = true;
          deleteTask(task.id, true);
        })
      );
    }
    if (actions.childElementCount > 0) {
      card.appendChild(actions);
    }
    return card;
  }

  function detailText(task) {
    switch (task.status) {
      case "queued":
        return "等待中";
      case "resolving":
        return "正在解析页面与画质…";
      case "downloading": {
        const parts = [];
        if (task.segments_total > 0) {
          parts.push(`${task.segments_done}/${task.segments_total} 分片`);
        }
        if (task.speed > 0) {
          parts.push(formatSpeed(task.speed));
        }
        if (task.eta > 0) {
          parts.push(`剩余 ${formatRemaining(task.eta)}`);
        }
        return parts.join(" · ") || "正在下载…";
      }
      case "merging": {
        const pct = Number(task.percent) || 0;
        return pct > 0 && pct < 100
          ? `正在合并为 MP4… ${pct.toFixed(0)}%`
          : "正在合并为 MP4…";
      }
      case "completed":
        return `已保存 · ${formatBytes(task.file_size || 0)}`;
      case "failed":
        return "下载失败，可重试";
      case "canceled":
        return "已取消，可重试";
      default:
        return "";
    }
  }

  async function runTaskAction(url, actionName, method) {
    try {
      await request(url, { method });
      showToast(`${actionName}成功`, "success");
      await loadState();
    } catch (err) {
      showToast(err.message || `${actionName}失败`, "error");
      state.lastStateJSON = "";
      await loadState();
    }
  }

  async function deleteTask(id, deleteFile) {
    const suffix = deleteFile ? "?delete_file=true" : "";
    try {
      await request(`/api/tasks/${encodeURIComponent(id)}${suffix}`, { method: "DELETE" });
      showToast(deleteFile ? "记录和文件已删除" : "记录已删除", "success");
      await loadState();
    } catch (err) {
      showToast(err.message, "error");
      state.lastStateJSON = "";
      await loadState();
    }
  }

  function clearProbe() {
    state.probe = null;
    els.probeResult.hidden = true;
    els.probeError.hidden = true;
    els.probeError.textContent = "";
  }

  function showProbeError(message) {
    els.probeError.textContent = message;
    els.probeError.hidden = false;
  }

  function renderProbe() {
    if (!state.probe) {
      els.probeResult.hidden = true;
      return;
    }
    const info = state.probe.info;
    const qualities = Array.isArray(info.qualities) ? info.qualities : [];
    const heights = Array.from(
      new Set(qualities.filter((q) => q.height > 0).map((q) => q.height))
    ).sort((a, b) => b - a);

    els.probeTitle.textContent = info.title || info.id || "未命名视频";
    els.probeTitle.title = els.probeTitle.textContent;
    const meta = [];
    if (info.id) {
      meta.push(info.id);
    }
    if (info.duration > 0) {
      meta.push(formatClock(info.duration));
    }
    meta.push(`${qualities.length} 个画质选项`);
    els.probeMeta.textContent = meta.join(" · ");
    els.probeQualityCount.textContent = heights.length ? `${heights.length} 种画质` : "默认画质";

    els.qualitySelect.replaceChildren();
    addOption(els.qualitySelect, "best", "最佳画质");
    for (const height of heights) {
      addOption(els.qualitySelect, String(height), `${height}p`);
    }
    els.probeResult.hidden = false;
  }

  function addOption(select, value, label) {
    const option = document.createElement("option");
    option.value = value;
    option.textContent = label;
    select.appendChild(option);
  }

  async function handleProbeSubmit(event) {
    event.preventDefault();
    if (els.probeButton.disabled) {
      return;
    }
    const url = els.urlInput.value.trim();
    if (!url) {
      showProbeError("请输入视频链接");
      return;
    }
    els.probeButton.disabled = true;
    els.probeButton.textContent = "解析中…";
    els.probeResult.hidden = true;
    els.probeError.hidden = true;
    try {
      const info = await request("/api/probe", { method: "POST", body: { url } });
      if (els.urlInput.value.trim() !== url) {
        return;
      }
      state.probe = { url, info };
      renderProbe();
    } catch (err) {
      state.probe = null;
      els.probeResult.hidden = true;
      if (els.urlInput.value.trim() === url) {
        showProbeError(err.message || "解析失败");
      }
    } finally {
      els.probeButton.disabled = false;
      els.probeButton.textContent = "解析";
    }
  }

  async function handleDownload() {
    if (!state.probe || els.downloadButton.disabled) {
      return;
    }
    const url = state.probe.url;
    els.downloadButton.disabled = true;
    els.downloadButton.textContent = "添加中…";
    try {
      await request("/api/tasks", {
        method: "POST",
        body: { url, quality: els.qualitySelect.value },
      });
      if (els.urlInput.value.trim() === url) {
        clearProbe();
        els.urlInput.value = "";
        els.urlInput.focus();
      }
      showToast("已加入下载队列", "success");
      setFilter("active");
      await loadState();
    } catch (err) {
      showProbeError(err.message || "添加任务失败");
    } finally {
      els.downloadButton.disabled = false;
      els.downloadButton.textContent = "开始下载";
    }
  }

  function setFilter(filter) {
    state.filter = filter;
    for (const tab of els.tabs) {
      tab.classList.toggle("active", tab.dataset.filter === filter);
    }
    renderTasks();
  }

  function resetProxyTest() {
    if (proxyTest) {
      proxyTest.abort();
      proxyTest = null;
    }
    els.proxyTest.hidden = !els.proxyInput.value.trim();
    els.proxyTest.disabled = false;
    els.proxyTestStatus.textContent = "";
    delete els.proxyTestStatus.dataset.result;
  }

  async function handleTestProxy() {
    const proxy = els.proxyInput.value.trim();
    if (!proxy || proxyTest) {
      return;
    }
    const controller = new AbortController();
    proxyTest = controller;
    els.proxyTest.disabled = true;
    els.proxyTestStatus.textContent = "正在通过代理访问测试站点…";
    delete els.proxyTestStatus.dataset.result;
    try {
      const result = await request("/api/settings/test-proxy", {
        method: "POST", body: { proxy }, signal: controller.signal,
      });
      if (proxyTest === controller) {
        els.proxyTestStatus.dataset.result = "success";
        els.proxyTestStatus.textContent = `代理可用（耗时 ${result.elapsed_ms} 毫秒）`;
      }
    } catch (err) {
      if (proxyTest === controller) {
        els.proxyTestStatus.dataset.result = "error";
        els.proxyTestStatus.textContent = err.message || "代理测试失败";
      }
    } finally {
      if (proxyTest === controller) {
        proxyTest = null;
        els.proxyTest.disabled = false;
      }
    }
  }

  function populateSettings() {
    els.proxyInput.value = state.settings.proxy || "";
    resetProxyTest();
    els.mediaModeSelect.value = state.settings.media_proxy_mode || "auto";
    els.segmentsInput.value = String(state.settings.segment_concurrency || 8);
    els.maxDownloadsInput.value = String(state.settings.max_concurrent_downloads || 1);
    els.settingsError.hidden = true;
    els.settingsError.textContent = "";
    els.authSettings.hidden = !state.authEnabled;
    els.authUsernameInput.value = state.authUsername || "";
    els.authPasswordInput.value = "";
    els.settingsNote.textContent = `下载目录：${state.downloadDir || "-"}。页面始终走上面的代理；自动模式在代理被 CDN 拦截时会尝试直连视频流（可能暴露本机 IP）。修改设置后，新任务会立即使用新配置。`;
  }

  function openSettings() {
    populateSettings();
    if (typeof els.settingsDialog.showModal === "function") {
      els.settingsDialog.showModal();
    } else {
      els.settingsDialog.setAttribute("open", "");
    }
  }

  function closeSettings() {
    resetProxyTest();
    if (typeof els.settingsDialog.close === "function") {
      els.settingsDialog.close();
    } else {
      els.settingsDialog.removeAttribute("open");
    }
  }

  function showSettingsError(message) {
    els.settingsError.textContent = message;
    els.settingsError.hidden = false;
  }

  async function handleSaveCredentials() {
    const username = els.authUsernameInput.value.trim();
    const password = els.authPasswordInput.value;
    if (!username) {
      showSettingsError("账号不能为空");
      return;
    }
    els.settingsError.hidden = true;
    els.authSettingsSave.disabled = true;
    try {
      const saved = await request("/api/auth/credentials", {
        method: "POST", body: { username, password },
      });
      state.authUsername = saved.username || username;
      els.authUsernameInput.value = state.authUsername;
      els.authPasswordInput.value = "";
      showToast("登录凭据已保存", "success");
    } catch (err) {
      showSettingsError(err.message || "保存登录凭据失败");
    } finally {
      els.authSettingsSave.disabled = false;
    }
  }

  async function handleSettingsSubmit(event) {
    event.preventDefault();
    const segmentConcurrency = Number.parseInt(els.segmentsInput.value, 10);
    const maxDownloads = Number.parseInt(els.maxDownloadsInput.value, 10);
    if (!Number.isInteger(segmentConcurrency) || segmentConcurrency < 1 || segmentConcurrency > 32) {
      showSettingsError("分片并发需要在 1 到 32 之间");
      return;
    }
    if (!Number.isInteger(maxDownloads) || maxDownloads < 1 || maxDownloads > 8) {
      showSettingsError("同时下载任务数需要在 1 到 8 之间");
      return;
    }
    els.settingsError.hidden = true;
    els.settingsSave.disabled = true;
    try {
      const saved = await request("/api/settings", {
        method: "POST",
        body: {
          proxy: els.proxyInput.value.trim(),
          media_proxy_mode: els.mediaModeSelect.value,
          segment_concurrency: segmentConcurrency,
          max_concurrent_downloads: maxDownloads,
        },
      });
      state.settings = saved;
      state.lastStateJSON = "";
      closeSettings();
      showToast("设置已保存", "success");
      await loadState();
    } catch (err) {
      showSettingsError(err.message || "保存失败");
    } finally {
      els.settingsSave.disabled = false;
    }
  }

  function showToast(message, type) {
    const toast = make("div", `toast ${type || ""}`.trim(), message);
    els.toastHost.appendChild(toast);
    window.setTimeout(() => {
      toast.remove();
    }, 4000);
  }

  function dateValue(value) {
    if (!value) {
      return 0;
    }
    const time = Date.parse(value);
    return Number.isNaN(time) ? 0 : time;
  }

  function formatDate(value) {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) {
      return "";
    }
    return date.toLocaleString("zh-CN", {
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
    });
  }

  function formatClock(totalSeconds) {
    const seconds = Math.max(0, Math.round(Number(totalSeconds) || 0));
    const hours = Math.floor(seconds / 3600);
    const minutes = Math.floor((seconds % 3600) / 60);
    const rest = seconds % 60;
    if (hours > 0) {
      return `${hours}:${String(minutes).padStart(2, "0")}:${String(rest).padStart(2, "0")}`;
    }
    return `${minutes}:${String(rest).padStart(2, "0")}`;
  }

  function formatRemaining(totalSeconds) {
    const seconds = Math.max(0, Math.round(Number(totalSeconds) || 0));
    if (seconds < 60) {
      return `${seconds} 秒`;
    }
    if (seconds < 3600) {
      return `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`;
    }
    return `${Math.floor(seconds / 3600)} 小时 ${Math.floor((seconds % 3600) / 60)} 分`;
  }

  function formatBytes(value) {
    let bytes = Number(value) || 0;
    if (bytes < 1024) {
      return `${bytes} B`;
    }
    const units = ["KiB", "MiB", "GiB", "TiB"];
    let unit = -1;
    do {
      bytes /= 1024;
      unit++;
    } while (bytes >= 1024 && unit < units.length - 1);
    return `${bytes.toFixed(1)} ${units[unit]}`;
  }

  function formatSpeed(value) {
    return `${formatBytes(value)}/s`;
  }

  let pollTimer = null;

  function stopPolling() {
    if (pollTimer !== null) {
      window.clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  function startPolling() {
    if (pollTimer !== null) {
      return;
    }
    loadState();
    pollTimer = window.setInterval(loadState, 1000);
  }

  function showLoginError(message) {
    els.loginError.textContent = message;
    els.loginError.hidden = false;
  }

  function clearLoginError() {
    els.loginError.hidden = true;
    els.loginError.textContent = "";
  }

  function applyLoginMode(setupRequired) {
    els.loginHeadingTitle.textContent = setupRequired ? "初始化管理员账号" : "欢迎回来";
    els.loginHeadingDesc.textContent = setupRequired
      ? "首次使用，请设置登录账号和密码"
      : "登录以管理你的下载任务";
    els.loginSubmit.textContent = setupRequired ? "创建并登录" : "登录";
  }

  function showLogin(setupRequired = false) {
    state.authSetupRequired = Boolean(setupRequired);
    stopPolling();
    ++stateSeq;
    els.authPasswordInput.value = "";
    if (els.settingsDialog.hasAttribute("open")) {
      closeSettings();
    }
    document.body.classList.remove("booting");
    els.bootScreen.hidden = true;
    els.appShell.hidden = true;
    els.loginView.hidden = false;
    state.lastStateJSON = "";
    applyLoginMode(state.authSetupRequired);
    clearLoginError();
    if (!els.loginUsername.value || state.authSetupRequired) {
      els.loginUsername.focus();
    } else {
      els.loginPassword.focus();
    }
  }

  function showApp() {
    document.body.classList.remove("booting");
    els.bootScreen.hidden = true;
    els.loginView.hidden = true;
    els.appShell.hidden = false;
    startPolling();
  }

  async function checkAuth() {
    try {
      const data = await request("/api/auth/status");
      state.authEnabled = Boolean(data.auth_enabled);
      state.authSetupRequired = Boolean(data.setup_required);
      if (state.authEnabled && !data.authenticated) {
        showLogin(state.authSetupRequired);
        return;
      }
      showApp();
      els.urlInput.focus();
    } catch (err) {
      showLogin(false);
      showLoginError("无法连接服务，请稍后重试");
    }
  }

  async function handleLoginSubmit(event) {
    event.preventDefault();
    const username = els.loginUsername.value.trim();
    const password = els.loginPassword.value;
    if (!username || !password) {
      showLoginError("请输入账号和密码");
      return;
    }
    const setup = state.authSetupRequired;
    els.loginSubmit.disabled = true;
    els.loginSubmit.textContent = setup ? "创建中…" : "登录中…";
    clearLoginError();
    try {
      await request(setup ? "/api/auth/setup" : "/api/login", {
        method: "POST",
        body: { username, password },
      });
      els.loginPassword.value = "";
      els.loginPassword.type = "password";
      els.passwordToggle.textContent = "显示";
      els.passwordToggle.setAttribute("aria-label", "显示密码");
      els.passwordToggle.setAttribute("aria-pressed", "false");
      state.authEnabled = true;
      state.authSetupRequired = false;
      state.authUsername = username;
      applyLoginMode(false);
      showApp();
      els.urlInput.focus();
    } catch (err) {
      showLoginError(err.message || (setup ? "创建失败，请重试" : "登录失败，请重试"));
      els.loginPassword.select();
    } finally {
      els.loginSubmit.disabled = false;
      applyLoginMode(state.authSetupRequired);
    }
  }

  async function handleLogout() {
    try {
      await request("/api/logout", { method: "POST" });
    } catch (err) {
      // Ignore network errors: clearing the local view is still the safest next step.
    }
    state.lastStateJSON = "";
    state.tasks = [];
    state.probe = null;
    els.loginForm.reset();
    els.loginPassword.type = "password";
    els.passwordToggle.textContent = "显示";
    els.passwordToggle.setAttribute("aria-label", "显示密码");
    els.passwordToggle.setAttribute("aria-pressed", "false");
    showLogin(false);
  }

  function togglePassword() {
    const hidden = els.loginPassword.type === "password";
    els.loginPassword.type = hidden ? "text" : "password";
    els.passwordToggle.textContent = hidden ? "隐藏" : "显示";
    els.passwordToggle.setAttribute("aria-label", hidden ? "隐藏密码" : "显示密码");
    els.passwordToggle.setAttribute("aria-pressed", String(hidden));
  }

  function init() {
    els.loginForm.addEventListener("submit", handleLoginSubmit);
    els.passwordToggle.addEventListener("click", togglePassword);
    els.loginUsername.addEventListener("input", clearLoginError);
    els.loginPassword.addEventListener("input", clearLoginError);
    els.logoutButton.addEventListener("click", handleLogout);
    els.probeForm.addEventListener("submit", handleProbeSubmit);
    els.downloadButton.addEventListener("click", handleDownload);
    els.urlInput.addEventListener("input", () => {
      els.probeError.hidden = true;
      els.probeError.textContent = "";
      if (state.probe && els.urlInput.value.trim() !== state.probe.url) {
        clearProbe();
      }
    });
    for (const tab of els.tabs) {
      tab.addEventListener("click", () => setFilter(tab.dataset.filter));
    }
    els.settingsButton.addEventListener("click", openSettings);
    els.settingsClose.addEventListener("click", closeSettings);
    els.settingsReset.addEventListener("click", populateSettings);
    els.settingsForm.addEventListener("submit", handleSettingsSubmit);
    els.proxyInput.addEventListener("input", resetProxyTest);
    els.proxyTest.addEventListener("click", handleTestProxy);
    els.authSettingsSave.addEventListener("click", handleSaveCredentials);
    els.settingsDialog.addEventListener("click", (event) => {
      if (event.target === els.settingsDialog) {
        closeSettings();
      }
    });
    els.settingsDialog.addEventListener("cancel", resetProxyTest);
    els.settingsDialog.addEventListener("close", () => {
      els.settingsError.hidden = true;
      els.settingsError.textContent = "";
    });
    checkAuth();
  }

  init();
})();
