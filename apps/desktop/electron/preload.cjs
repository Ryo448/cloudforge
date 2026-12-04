const { contextBridge, ipcRenderer } = require("electron");
const languageArgument = process.argv.find((arg) =>
  arg.startsWith("--cloudforge-languages="),
);
contextBridge.exposeInMainWorld("cloudforgePlatform", {
  systemLanguages:
    languageArgument?.split("=")[1]?.split(",").filter(Boolean) ?? [],
});
contextBridge.exposeInMainWorld("windowControls", {
  isMaximized: () => ipcRenderer.invoke("window:is-maximized"),
  action: (action) => ipcRenderer.invoke("window:action", action),
  onMaximized: (callback) => {
    const listener = (_event, maximized) => callback(maximized);
    ipcRenderer.on("window:maximized", listener);
    return () => ipcRenderer.removeListener("window:maximized", listener);
  },
});
contextBridge.exposeInMainWorld("cloudforge", {
  setLocale: (locale) => ipcRenderer.invoke("locale:set", locale),
  updateState: () => ipcRenderer.invoke("update:state"),
  installUpdate: () => ipcRenderer.invoke("update:install"),
  dismissUpdate: () => ipcRenderer.invoke("update:dismiss"),
  onUpdateState: (callback) => {
    const listener = (_event, state) => callback(state);
    ipcRenderer.on("update:state", listener);
    return () => ipcRenderer.removeListener("update:state", listener);
  },
  openDBeaver: (session, database) =>
    ipcRenderer.invoke("dbeaver:open", session, database),
  detachDBeaver: (session, name) =>
    ipcRenderer.invoke("dbeaver:detach", session, name),
  onDBeaverDetachedClosed: (callback) => {
    const listener = (_event, database) => callback(database);
    ipcRenderer.on("dbeaver:detached-closed", listener);
    return () =>
      ipcRenderer.removeListener("dbeaver:detached-closed", listener);
  },
  layoutDBeaver: (session, bounds) =>
    ipcRenderer.send("dbeaver:layout", session, bounds),
  closeDBeaver: (session) => ipcRenderer.send("dbeaver:close", session),
  request: (method, path, body) =>
    ipcRenderer.invoke("core:request", method, path, body),
  readMedia: (id, path) => ipcRenderer.invoke("core:media", id, path),
  reconnect: () => ipcRenderer.invoke("core:reconnect"),
  chooseDirectory: () => ipcRenderer.invoke("project:choose"),
  importEnvironment: (id) => ipcRenderer.invoke("environment:import", id),
  exportEnvironment: (id, content) =>
    ipcRenderer.invoke("environment:export", id, content),
  openProject: (id) => ipcRenderer.invoke("project:open", id),
  openTerminal: (id) => ipcRenderer.invoke("project:terminal", id),
  openExternal: (url) => ipcRenderer.invoke("external:open", url),
  pickSnapshot: (id, engine) => ipcRenderer.invoke("snapshot:pick", id, engine),
  importSnapshot: (id, token, postgresDatabase) =>
    ipcRenderer.invoke("snapshot:import", id, token, postgresDatabase),
  downloadSnapshot: (id, remoteId, name, provider) =>
    ipcRenderer.invoke("snapshot:download", id, remoteId, name, provider),
  copy: (text) => ipcRenderer.invoke("clipboard:copy", text),
  watchProject: (id) => ipcRenderer.invoke("core:watch", id),
  onState: (callback) => {
    const listener = (_event, state) => callback(state);
    ipcRenderer.on("core:state", listener);
    return () => ipcRenderer.removeListener("core:state", listener);
  },
});
