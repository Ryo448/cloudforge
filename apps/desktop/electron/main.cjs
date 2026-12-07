const {
  app,
  BrowserWindow,
  ipcMain,
  dialog,
  shell,
  clipboard,
} = require("electron");
const path = require("node:path");
const { randomUUID } = require("node:crypto");
const fs = require("node:fs/promises");
const { spawn } = require("node:child_process");
const { StringDecoder } = require("node:string_decoder");
const WebSocket = require("ws");
const { pathToFileURL } = require("node:url");
const { createCoreManager } = require("./core-lifecycle.cjs");
const { createUpdater, startWindowsInstaller } = require("./updater.cjs");
const { dialogs, systemLanguageArguments } = require("./locales.cjs");
const { autoUpdater } = require("electron-updater");
const {
  openDBeaver,
  layoutDBeaver,
  closeDBeaver,
  detachDBeaver,
  detachedDBeaverWindow,
  hasDBeaver,
} = require("./dbeaver-view.cjs");
app.setName("Cloudforge");
let currentLocale = "en-US";
const root = path.resolve(__dirname, "../../..");
const iconPath = app.isPackaged
  ? path.join(process.resourcesPath, "icon.png")
  : path.join(root, "assets/icon/icon.png");
const dataDir =
  process.env.CLOUDFORGE_DATA ||
  path.join(app.getPath("appData"), "Cloudforge");
const profileDir = path.join(dataDir, "electron");
require("node:fs").mkdirSync(profileDir, { recursive: true });
app.setPath("userData", profileDir);
const address = "http://127.0.0.1:28931";
const coreAPIVersion = 12;
const appVersion = require("../package.json").version;
const coreManager = createCoreManager({
  binary: path.join(
    app.isPackaged ? process.resourcesPath : path.join(root, "dist/core"),
    process.platform === "win32" ? "cloudforge-core.exe" : "cloudforge-core",
  ),
  web: app.isPackaged
    ? path.join(process.resourcesPath, "web")
    : path.join(root, "apps/web/dist"),
  dataDir,
  version: appVersion,
  apiVersion: coreAPIVersion,
  request,
  resetKey: () => {
    key = undefined;
  },
});
const pendingUpdatePath = path.join(profileDir, "pending-update.json");
let installerStarted = false;
const updates = createUpdater({
  updater: autoUpdater,
  currentVersion: appVersion,
  enabled:
    app.isPackaged &&
    (process.platform === "win32" ||
      (process.platform === "linux" && !!process.env.APPIMAGE)),
  publish: (state) => {
    if (window && !window.isDestroyed())
      window.webContents.send("update:state", state);
  },
  prepareInstall: async () => {
    await closeDBeaver();
    closing = true;
    clearTimeout(retry);
    socket?.close();
    await coreManager.stop();
  },
  recover: async () => {
    closing = false;
    await ensureCore();
    connectEvents();
  },
  pending: {
    load: async () => JSON.parse(await fs.readFile(pendingUpdatePath, "utf8")),
    save: async (update) => {
      const temp = `${pendingUpdatePath}.tmp`;
      try {
        await fs.writeFile(temp, JSON.stringify(update));
        await fs.rename(temp, pendingUpdatePath);
      } finally {
        await fs.rm(temp, { force: true }).catch(() => {});
      }
    },
    clear: () => fs.rm(pendingUpdatePath, { force: true }),
  },
  launchInstaller:
    process.platform === "win32"
      ? async (file) => {
          await startWindowsInstaller(file);
          installerStarted = true;
          app.quit();
        }
      : undefined,
});
const terminalSessions = new Map();
let pickedSnapshot;
let window,
  coreStartupError,
  key,
  socket,
  retry,
  watchedProject = "",
  closing = false;
if (!app.requestSingleInstanceLock()) {
  app.quit();
} else {
  app.on("second-instance", () => {
    window?.show();
    window?.focus();
  });
  app.whenReady().then(async () => {
    const restarting = await updates.resume(process.argv.includes("--updated"));
    if (restarting) createWindow();
    await ensureCore().catch((error) => console.error("Core:", error.message));
    if (!restarting) createWindow();
    connectEvents();
    updates.start();
  });
}
async function request(method, route, body, timeout) {
  if (!key)
    key = (await fs.readFile(path.join(dataDir, "admin.key"), "utf8")).trim();
  const response = await fetch(address + route, {
    method,
    headers: {
      Authorization: `Bearer ${key}`,
      "Content-Type": "application/json",
    },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(
      timeout ?? (route.includes("/install") ? 250000 : 120000),
    ),
  });
  if (response.status === 204) return undefined;
  const responseText = await response.text();
  let result;
  try {
    result = JSON.parse(responseText);
  } catch {
    const detail = responseText.trim().slice(0, 500);
    const status = `HTTP ${response.status}`;
    if (
      response.status === 404 &&
      method === "DELETE" &&
      /^\/api\/projects\/[A-Za-z0-9_-]+$/.test(route)
    )
      throw new Error(
        "O Core em execução não reconhece a exclusão de projetos. Reinicie o Windows e abra o Cloudforge novamente para carregar o Core atualizado.",
      );
    if (response.ok) throw new Error(`Resposta inválida do Core (${status})`);
    throw new Error(
      detail
        ? `O Core respondeu ${status}: ${detail}`
        : `O Core respondeu sem JSON (${status})`,
    );
  }
  if (!response.ok)
    throw new Error(result.error || `Erro HTTP ${response.status}`);
  return result;
}
function openTuiWindow(project) {
  const terminal = new BrowserWindow({
    width: 1000,
    height: 700,
    minWidth: 600,
    minHeight: 400,
    backgroundColor: "#080a0d",
    icon: iconPath,
    title: `Terminal · ${project.name}`,
    frame: false,
    autoHideMenuBar: true,
    webPreferences: {
      preload: path.join(__dirname, "terminal-preload.cjs"),
      additionalArguments: systemLanguageArguments(),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
      webSecurity: true,
    },
  });
  terminal.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  terminal.webContents.on("will-navigate", (event) => event.preventDefault());
  const session = {
    terminal,
    projectId: project.id,
    ready: false,
    socket: null,
    retry: null,
    cols: 100,
    rows: 30,
  };
  const webContentsId = terminal.webContents.id;
  terminalSessions.set(webContentsId, session);
  terminal.on("closed", () => {
    terminalSessions.delete(webContentsId);
    clearTimeout(session.retry);
    session.socket?.close();
  });
  watchWindowState(terminal);
  if (process.env.CLOUDFORGE_DEV === "1")
    terminal.loadURL(
      `http://127.0.0.1:5173/?project=${encodeURIComponent(project.name)}#tui`,
    );
  else
    terminal.loadFile(path.join(__dirname, "../dist/index.html"), {
      query: { project: project.name },
      hash: "tui",
    });
}
function watchWindowState(target) {
  const sendState = () =>
    target.webContents.send("window:maximized", target.isMaximized());
  target.on("maximize", sendState);
  target.on("unmaximize", sendState);
}
function connectTerminal(session) {
  if (!session.ready || session.terminal.isDestroyed() || closing) return;
  clearTimeout(session.retry);
  if (session.socket) {
    session.socket.removeAllListeners();
    session.socket.on("error", () => {});
    session.socket.close();
  }
  const ws = new WebSocket(
    address.replace("http:", "ws:") +
      `/api/projects/${session.projectId}/terminal`,
    {
      headers: { Authorization: `Bearer ${key}` },
      maxPayload: 2 * 1024 * 1024,
    },
  );
  const decoder = new StringDecoder("utf8");
  session.socket = ws;
  ws.on("open", () => {
    if (session.terminal.isDestroyed()) return;
    session.terminal.webContents.send("terminal:reset");
    ws.send(
      JSON.stringify({
        type: "resize",
        cols: session.cols,
        rows: session.rows,
      }),
    );
  });
  ws.on("message", (data) => {
    if (!session.terminal.isDestroyed())
      session.terminal.webContents.send("terminal:data", decoder.write(data));
  });
  ws.on("error", () => {});
  ws.on("close", () => {
    decoder.end();
    if (session.socket === ws) session.socket = null;
    if (!session.terminal.isDestroyed() && !closing)
      session.retry = setTimeout(() => connectTerminal(session), 1500);
  });
}
function terminalSession(event) {
  const session = terminalSessions.get(event.sender.id);
  if (!session || event.senderFrame !== session.terminal.webContents.mainFrame)
    throw new Error("Origem do terminal inválida");
  return session;
}
async function ensureCore() {
  updates.restarting();
  try {
    await coreManager.ensure();
    coreStartupError = undefined;
    await updates.finishRestart();
  } catch (error) {
    coreStartupError = error;
    await updates.finishRestart(error);
    throw error;
  }
}
function createWindow() {
  window = new BrowserWindow({
    width: 1320,
    height: 880,
    minWidth: 900,
    minHeight: 650,
    backgroundColor: "#0b0d11",
    icon: iconPath,
    title: "Cloudforge",
    frame: false,
    autoHideMenuBar: true,
    webPreferences: {
      preload: path.join(__dirname, "preload.cjs"),
      additionalArguments: systemLanguageArguments(),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
      webSecurity: true,
    },
  });
  const dev = process.env.CLOUDFORGE_DEV === "1";
  window.webContents.on("console-message", (details) => {
    console.error(
      `[Renderer:${details.level}] ${details.message} (${details.sourceId}:${details.lineNumber})`,
    );
  });
  window.webContents.on(
    "did-fail-load",
    (_event, errorCode, errorDescription, validatedURL) => {
      console.error(
        `Falha ao carregar a interface (${errorCode}): ${errorDescription} — ${validatedURL}`,
      );
    },
  );
  if (dev) window.loadURL("http://127.0.0.1:5173");
  else window.loadFile(path.join(__dirname, "../dist/index.html"));
  window.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
  window.webContents.on("will-navigate", (event) => event.preventDefault());
  window.webContents.session.setPermissionRequestHandler(
    (_wc, _permission, callback) => callback(false),
  );
  window.on("close", (event) => {
    if (
      process.platform === "win32" &&
      updates.state().status === "installing" &&
      !installerStarted
    ) {
      event.preventDefault();
      return;
    }
    if (!hasDBeaver()) return;
    event.preventDefault();
    const target = window;
    void closeDBeaver().finally(() => {
      if (!target.isDestroyed()) target.close();
    });
  });
  window.on("closed", () => {
    window = undefined;
  });
  watchWindowState(window);
}
function checkSender(event) {
  if (
    !window ||
    event.sender !== window.webContents ||
    event.senderFrame !== window.webContents.mainFrame
  )
    throw new Error("Origem IPC inválida");
  const expected =
    process.env.CLOUDFORGE_DEV === "1"
      ? "http://127.0.0.1:5173/"
      : pathToFileURL(path.join(__dirname, "../dist/index.html")).href;
  if (event.senderFrame.url !== expected)
    throw new Error("Documento IPC não autorizado");
}
function controlledWindow(event) {
  if (window && event.sender === window.webContents) {
    checkSender(event);
    return window;
  }
  const detached = detachedDBeaverWindow(event);
  if (detached) return detached;
  return terminalSession(event).terminal;
}
ipcMain.handle("update:state", (event) => {
  checkSender(event);
  return updates.state();
});
ipcMain.handle("locale:set", (event, locale) => {
  checkSender(event);
  if (typeof locale === "string" && Object.hasOwn(dialogs, locale))
    currentLocale = locale;
});
ipcMain.handle("update:install", (event) => {
  checkSender(event);
  return updates.install();
});
ipcMain.handle("update:dismiss", (event) => {
  checkSender(event);
  return updates.dismiss();
});
ipcMain.handle("window:is-maximized", (event) =>
  controlledWindow(event).isMaximized(),
);
ipcMain.handle("window:action", (event, action) => {
  const target = controlledWindow(event);
  if (action === "minimize") target.minimize();
  else if (action === "maximize") {
    if (target.isMaximized()) target.unmaximize();
    else target.maximize();
  } else if (action === "close") target.close();
  else throw new Error("Ação de janela inválida");
});
const routes = [
  [
    "GET",
    /^\/api\/databases\/[a-f0-9]{32}\/snapshots(?:\/(?:status|recoverable))?$/,
  ],
  [
    "POST",
    /^\/api\/databases\/[a-f0-9]{32}\/snapshots(?:\/(?:restore|delete))?$/,
  ],
  ["PUT", /^\/api\/databases\/[a-f0-9]{32}\/snapshots\/schedule$/],
  ["PUT", /^\/api\/databases\/[a-f0-9]{32}\/snapshots\/automatic$/],
  ["PUT", /^\/api\/databases\/[a-f0-9]{32}\/snapshots\/provider$/],
  ["POST", /^\/api\/snapshots\/drive\/(?:connect|disconnect)$/],
  ["GET", /^\/api\/snapshots\/drive$/],
  ["PUT", /^\/api\/snapshots\/drive$/],
  ["GET", /^\/api\/snapshots\/r2$/],
  ["PUT", /^\/api\/snapshots\/r2$/],
  ["DELETE", /^\/api\/snapshots\/r2$/],
  ["POST", /^\/api\/snapshots\/r2\/test$/],
  ["GET", /^\/api\/databases(?:\/[a-f0-9]{32}(?:\?period=(?:10m|1h|24h))?)?$/],
  ["GET", /^\/api\/databases\/[a-f0-9]{32}\/certificates\/(?:pem|crt|key)$/],
  ["POST", /^\/api\/databases(?:\/[a-f0-9]{32}\/(?:credentials|password))?$/],
  ["POST", /^\/api\/databases\/lan\/firewall$/],
  ["PATCH", /^\/api\/databases\/[a-f0-9]{32}$/],
  ["GET", /^\/api\/databases\/[a-f0-9]{32}\/tunnel$/],
  ["POST", /^\/api\/databases\/[a-f0-9]{32}\/tunnel$/],
  ["DELETE", /^\/api\/databases\/[a-f0-9]{32}\/tunnel$/],
  ["GET", /^\/api\/access-tcp$/],
  ["POST", /^\/api\/access-tcp$/],
  ["PATCH", /^\/api\/access-tcp\/[A-Za-z0-9_-]{22}$/],
  ["DELETE", /^\/api\/access-tcp\/[A-Za-z0-9_-]{22}$/],
  [
    "GET",
    /^\/api\/(health|state|projects|sessions|cloudflare\/(domains|zones|status)|cluster\/(status|audit))$/,
  ],
  [
    "POST",
    /^\/api\/(setup|projects|projects\/inspect|username|password|autostart|cloudflare\/(login|cancel-login|provision|verify|recover|panel-domain|retry-panel-cleanup|republish-panel|protocol)|cluster\/(primary\/enable|invites|link|unlink-cancel))$/,
  ],
  ["PATCH", /^\/api\/cluster\/profile$/],
  ["POST", /^\/api\/cluster\/nodes\/[A-Za-z0-9_-]+\/(approve|reject)$/],
  ["PATCH", /^\/api\/cluster\/nodes\/[A-Za-z0-9_-]+$/],
  ["DELETE", /^\/api\/cluster\/nodes\/[A-Za-z0-9_-]+$/],
  ["PUT", /^\/api\/cluster\/grants$/],
  ["GET", /^\/api\/projects\/[A-Za-z0-9_-]+\/(logs|files|file)(\?[^#]*)?$/],
  ["PUT", /^\/api\/projects\/[A-Za-z0-9_-]+\/file$/],
  [
    "GET",
    /^\/api\/projects\/[A-Za-z0-9_-]+\/environment(\?file=[^#]{1,1024})?$/,
  ],
  ["PUT", /^\/api\/projects\/[A-Za-z0-9_-]+\/environment$/],
  ["POST", /^\/api\/projects\/[A-Za-z0-9_-]+\/environment-import$/],
  ["POST", /^\/api\/projects\/[A-Za-z0-9_-]+\/(action|route)$/],
  [
    "PATCH",
    /^\/api\/projects\/[A-Za-z0-9_-]+\/(port|startup|terminal-enabled)$/,
  ],
  ["DELETE", /^\/api\/projects\/[A-Za-z0-9_-]+(?:\/route)?$/],
  ["DELETE", /^\/api\/sessions\/[A-Za-z0-9_-]+$/],
];
ipcMain.handle("core:request", async (event, method, route, body) => {
  checkSender(event);
  if (coreStartupError) throw coreStartupError;
  if (
    typeof method !== "string" ||
    typeof route !== "string" ||
    route.length > 8192 ||
    !routes.some(([m, re]) => m === method && re.test(route))
  )
    throw new Error("Operação não permitida");
  const maxBody = route.endsWith("/file")
    ? 32 * 1024 * 1024
    : route.endsWith("/environment")
      ? 1024 * 1024
      : 32768;
  if (body !== undefined && JSON.stringify(body).length > maxBody)
    throw new Error("Dados excedem o limite");
  return request(method, route, body);
});
const dbeaverFonts = [
  ["IBM Plex Sans", "ibm-plex-sans", 400],
  ["IBM Plex Sans", "ibm-plex-sans", 500],
  ["IBM Plex Sans", "ibm-plex-sans", 600],
  ["IBM Plex Mono", "ibm-plex-mono", 400],
].map(([family, slug, weight]) => ({
  family,
  weight,
  file: path.join(
    app.isPackaged
      ? path.join(process.resourcesPath, "dbeaver/fonts")
      : path.join(root, `node_modules/@fontsource/${slug}/files`),
    `${slug}-latin-${weight}-normal.woff2`,
  ),
}));
ipcMain.handle("dbeaver:open", (event, session, id) => {
  checkSender(event);
  if (
    typeof session !== "string" ||
    !/^[a-f0-9-]{36}$/.test(session) ||
    typeof id !== "string" ||
    !/^[a-f0-9]{32}$/.test(id)
  )
    throw new Error("Sessão do DBeaver inválida.");
  const bundle = app.isPackaged
    ? path.join(process.resourcesPath, "dbeaver/runtime.tar.gz")
    : path.join(root, "dist/dbeaver/runtime.tar.gz");
  return openDBeaver(
    window,
    session,
    id,
    () => request("POST", `/api/databases/${id}/dbeaver`),
    bundle,
    dbeaverFonts,
    currentLocale,
  );
});
ipcMain.handle("dbeaver:detach", async (event, session, name) => {
  checkSender(event);
  if (
    typeof session !== "string" ||
    !/^[a-f0-9-]{36}$/.test(session) ||
    typeof name !== "string" ||
    !name.trim() ||
    name.length > 120
  )
    throw new Error("Janela do DBeaver inválida.");
  const titlebarURL =
    process.env.CLOUDFORGE_DEV === "1"
      ? new URL("http://127.0.0.1:5173/")
      : pathToFileURL(path.join(__dirname, "../dist/index.html"));
  titlebarURL.searchParams.set("database", name);
  titlebarURL.hash = "dbeaver";
  const detachedWindow = await detachDBeaver(
    session,
    name,
    iconPath,
    titlebarURL.href,
    (database) => {
      if (window && !window.isDestroyed())
        window.webContents.send("dbeaver:detached-closed", database);
    },
  );
  watchWindowState(detachedWindow);
});
ipcMain.on("dbeaver:layout", (event, session, bounds) => {
  try {
    checkSender(event);
  } catch {
    return;
  }
  layoutDBeaver(session, bounds);
});
ipcMain.on("dbeaver:close", (event, session) => {
  try {
    checkSender(event);
  } catch {
    return;
  }
  if (typeof session === "string" && session) void closeDBeaver(session);
});
const snapshotFormats = {
  postgresql: ["dump", "sql", "zip"],
  mysql: ["sql", "sql.gz"],
  mongodb: ["archive.gz"],
  redis: ["rdb"],
};
const snapshotDatabaseID = /^[a-f0-9]{32}$/;
ipcMain.handle("snapshot:pick", async (event, id, engine) => {
  checkSender(event);
  if (!snapshotDatabaseID.test(id) || !Object.hasOwn(snapshotFormats, engine))
    throw new Error("Banco de destino inválido");
  pickedSnapshot = undefined;
  const extensions = [
    ...new Set(
      snapshotFormats[engine].map((format) => format.split(".").at(-1)),
    ),
  ];
  const selected = await dialog.showOpenDialog(window, {
    title: dialogs[currentLocale].importBackup,
    properties: ["openFile"],
    filters: [{ name: dialogs[currentLocale].backupFiles, extensions }],
  });
  if (selected.canceled || !selected.filePaths.length) return null;
  const file = selected.filePaths[0];
  const name = path.basename(file);
  if (
    !snapshotFormats[engine].some((format) =>
      name.toLowerCase().endsWith("." + format),
    )
  )
    throw new Error("A extensão do arquivo é incompatível com o banco");
  const token = randomUUID();
  pickedSnapshot = { token, id, file };
  return { token, name };
});
ipcMain.handle(
  "snapshot:import",
  async (event, id, token, postgresDatabase) => {
    checkSender(event);
    if (
      !snapshotDatabaseID.test(id) ||
      pickedSnapshot?.id !== id ||
      pickedSnapshot.token !== token
    )
      throw new Error("Selecione novamente o arquivo de backup");
    const { file } = pickedSnapshot;
    const result = await request(
      "POST",
      "/api/databases/" + id + "/snapshots/import",
      {
        path: file,
        postgresDatabase,
        confirm: true,
      },
    );
    if (pickedSnapshot?.token === token) pickedSnapshot = undefined;
    return result;
  },
);
ipcMain.handle(
  "snapshot:download",
  async (event, id, remoteId, name, provider = "google_drive") => {
    checkSender(event);
    const validProvider =
      provider === "google_drive" || provider === "cloudflare_r2";
    const validRemoteId =
      typeof remoteId === "string" &&
      (provider === "google_drive"
        ? /^[A-Za-z0-9_-]{1,150}$/.test(remoteId)
        : remoteId.length >= 1 &&
          remoteId.length <= 1024 &&
          !remoteId.startsWith("/") &&
          !remoteId.includes("..") &&
          !remoteId.includes("\\") &&
          !remoteId.includes("//") &&
          !/[\x00-\x1f\x7f]/.test(remoteId));
    if (
      !snapshotDatabaseID.test(id) ||
      !validProvider ||
      !validRemoteId ||
      typeof name !== "string" ||
      !/^snapshot_\d{4}-\d{2}-\d{2}_\d{2}-\d{2}\.(?:zip|dump|sql\.gz|archive\.gz|rdb)$/.test(
        name,
      )
    )
      throw new Error("Snapshot inválido");
    const selected = await dialog.showSaveDialog(window, {
      title: dialogs[currentLocale].downloadSnapshot,
      defaultPath: path.join(app.getPath("downloads"), name),
    });
    if (selected.canceled || !selected.filePath) return null;
    return request("POST", "/api/databases/" + id + "/snapshots/download", {
      provider,
      remoteId,
      driveId: remoteId,
      path: selected.filePath,
    });
  },
);
ipcMain.handle("core:media", async (event, id, filePath) => {
  checkSender(event);
  if (
    !/^[A-Za-z0-9_-]+$/.test(id) ||
    typeof filePath !== "string" ||
    filePath.length > 4096
  )
    throw new Error("Arquivo de mídia inválido");
  if (!key)
    key = (await fs.readFile(path.join(dataDir, "admin.key"), "utf8")).trim();
  const response = await fetch(
    `${address}/api/projects/${id}/media?path=${encodeURIComponent(filePath)}`,
    {
      headers: { Authorization: `Bearer ${key}` },
      signal: AbortSignal.timeout(120000),
    },
  );
  if (!response.ok) {
    const detail = await response.text();
    try {
      throw new Error(JSON.parse(detail).error);
    } catch (error) {
      if (error instanceof SyntaxError)
        throw new Error(`Erro HTTP ${response.status}`);
      throw error;
    }
  }
  const bytes = await response.arrayBuffer();
  if (bytes.byteLength > 100 * 1024 * 1024)
    throw new Error("Prévia limitada a arquivos de até 100 MB");
  return {
    type: response.headers.get("content-type") || "application/octet-stream",
    data: new Uint8Array(bytes),
  };
});
ipcMain.handle("core:reconnect", async (event) => {
  checkSender(event);
  await ensureCore();
  connectEvents();
  return true;
});
ipcMain.handle("project:choose", async (event) => {
  checkSender(event);
  const result = await dialog.showOpenDialog(window, {
    title: dialogs[currentLocale].chooseDirectory,
    properties: ["openDirectory"],
  });
  return result.canceled ? null : result.filePaths[0];
});
async function environmentProject(event, id) {
  checkSender(event);
  if (typeof id !== "string" || !/^[A-Za-z0-9_-]{1,64}$/.test(id))
    throw new Error("Projeto inválido");
  const projects = await request("GET", "/api/projects");
  const project = projects.find((item) => item.id === id);
  if (!project) throw new Error("Projeto não encontrado");
  return project;
}
ipcMain.handle("environment:import", async (event, id) => {
  const project = await environmentProject(event, id);
  const result = await dialog.showOpenDialog(window, {
    title: dialogs[currentLocale].importEnvironment,
    properties: ["openFile"],
  });
  if (result.canceled) return null;
  const source = result.filePaths[0];
  const originalName = path.basename(source);
  const name =
    (originalName === ".env" || originalName.startsWith(".env.")) &&
    !/\.(example|sample|template)$/.test(originalName)
      ? originalName
      : ".env";
  const info = await fs.stat(source);
  if (!info.isFile() || info.size > 1024 * 1024)
    throw new Error("O arquivo deve ter até 1 MB");
  const target = path.join(project.path, name);
  if (path.resolve(source).toLowerCase() !== path.resolve(target).toLowerCase())
    await fs.copyFile(
      source,
      target,
      require("node:fs").constants.COPYFILE_EXCL,
    );
  return name;
});
ipcMain.handle("environment:export", async (event, id, content) => {
  await environmentProject(event, id);
  const environment = await request("GET", `/api/projects/${id}/environment`);
  if (environment.mode !== "exclusive")
    throw new Error("Exportação disponível apenas para variáveis exclusivas");
  if (typeof content !== "string" || content.length > 1024 * 1024)
    throw new Error("Conteúdo inválido");
  const result = await dialog.showSaveDialog(window, {
    title: dialogs[currentLocale].exportEnvironment,
    defaultPath: ".env",
  });
  if (result.canceled || !result.filePath) return false;
  await fs.writeFile(result.filePath, content, { mode: 0o600 });
  return true;
});
ipcMain.handle("project:open", async (event, id) => {
  checkSender(event);
  if (typeof id !== "string") throw new Error("Projeto inválido");
  const projects = await request("GET", "/api/projects");
  const project = projects.find((p) => p.id === id);
  if (!project) throw new Error("Projeto não encontrado");
  const error = await shell.openPath(project.path);
  if (error) throw new Error(error);
});
ipcMain.handle("project:terminal", async (event, id) => {
  checkSender(event);
  if (typeof id !== "string" || !/^[A-Za-z0-9_-]{1,64}$/.test(id))
    throw new Error("Projeto inválido");
  const projects = await request("GET", "/api/projects");
  const project = projects.find((item) => item.id === id);
  if (!project) throw new Error("Projeto não encontrado");
  if (!project.terminalEnabled)
    throw new Error("Ative o terminal deste projeto nas configurações");
  if (
    project.execution.actualState === "online" &&
    !project.execution.terminalReady
  )
    throw new Error(
      "Reinicie o projeto uma vez para ativar o terminal nesta execução.",
    );
  if (
    !["online", "starting", "restarting"].includes(
      project.execution.actualState,
    )
  )
    await request("POST", `/api/projects/${id}/action`, { action: "start" });
  openTuiWindow(project);
});
ipcMain.on("terminal:ready", (event) => {
  const session = terminalSession(event);
  session.ready = true;
  connectTerminal(session);
});
ipcMain.on("terminal:write", (event, data) => {
  const session = terminalSession(event);
  if (
    typeof data === "string" &&
    data.length <= 65536 &&
    session.socket?.readyState === WebSocket.OPEN
  )
    session.socket.send(JSON.stringify({ type: "input", data }));
});
ipcMain.on("terminal:resize", (event, cols, rows) => {
  const session = terminalSession(event);
  if (
    Number.isInteger(cols) &&
    Number.isInteger(rows) &&
    cols >= 20 &&
    cols <= 500 &&
    rows >= 5 &&
    rows <= 200
  ) {
    session.cols = cols;
    session.rows = rows;
    if (session.socket?.readyState === WebSocket.OPEN)
      session.socket.send(JSON.stringify({ type: "resize", cols, rows }));
  }
});
ipcMain.handle("external:open", async (event, url) => {
  checkSender(event);
  if (
    typeof url !== "string" ||
    url.length > 4096 ||
    new URL(url).protocol !== "https:"
  )
    throw new Error("Endereço HTTPS inválido");
  await shell.openExternal(url);
});
ipcMain.handle("clipboard:copy", async (event, text) => {
  checkSender(event);
  if (typeof text !== "string" || text.length > 1024 * 1024)
    throw new Error("Texto inválido");
  clipboard.writeText(text);
});
ipcMain.handle("core:watch", async (event, id) => {
  checkSender(event);
  if (
    typeof id !== "string" ||
    (id !== "" && !/^[A-Za-z0-9_-]{1,64}$/.test(id))
  )
    throw new Error("Projeto inválido");
  if (id) {
    const projects = await request("GET", "/api/projects");
    if (!projects.some((p) => p.id === id))
      throw new Error("Projeto não encontrado");
  }
  watchedProject = id;
  connectEvents();
});
function connectEvents() {
  if (coreStartupError) return;
  if (closing || !window || !key) return;
  clearTimeout(retry);
  if (socket) {
    socket.removeAllListeners();
    socket.on("error", () => {});
    socket.close();
  }
  socket = new WebSocket(
    address.replace("http:", "ws:") +
      "/api/events" +
      (watchedProject ? "?project=" + encodeURIComponent(watchedProject) : ""),
    {
      headers: { Authorization: `Bearer ${key}` },
      maxPayload: 4 * 1024 * 1024,
    },
  );
  socket.on("message", (data) => {
    try {
      window?.webContents.send("core:state", JSON.parse(data.toString()));
    } catch {}
  });
  socket.on("error", () => {});
  socket.on("close", () => {
    if (!closing && window) retry = setTimeout(connectEvents, 3000);
  });
}
app.on("window-all-closed", () => app.quit());
app.on("before-quit", (event) => {
  if (hasDBeaver()) {
    event.preventDefault();
    void closeDBeaver().finally(() => app.quit());
  }
  closing = true;
  clearTimeout(retry);
  socket?.close();
});
