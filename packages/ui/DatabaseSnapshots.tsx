import { formatDate, getLocale, t, translateMessage } from "./i18n";
import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  CalendarClock,
  Check,
  Cloud,
  Download,
  HardDrive,
  History,
  Plus,
  RefreshCw,
  RotateCcw,
  Settings2,
  Trash2,
  Upload,
} from "lucide-react";
import { bytes, ErrorMessage, Modal, Spinner } from "./index";
import type {
  BackupProvider,
  CloudflareR2State,
  GoogleDriveState,
} from "../shared-types";
import "./database-snapshots.css";

type Job = {
  id: string;
  status: "running" | "success" | "error" | "warning";
  detail: string;
  progress?: number;
};
type Schedule = {
  frequency: "manual" | "daily" | "weekly";
  days: number[];
  times: string[];
  limit: number;
  paused: boolean;
  last?: string;
  next?: string;
};
type DriveSnapshot = {
  id: string;
  provider?: BackupProvider;
  remoteId?: string;
  driveId: string;
  databaseId: string;
  engine: string;
  created: string;
  mode: "automatic" | "manual";
  size: number;
  name: string;
  version: string;
  postgresDatabase?: string;
  machine: string;
};
type SnapshotState = {
  provider?: BackupProvider;
  drive: GoogleDriveState;
  r2?: CloudflareR2State;
  schedule: Schedule;
  job?: Job;
  snapshots: DriveSnapshot[] | null;
  listError?: string;
  secondaryListError?: string;
};
type ChosenFile = { name: string; token: string };
type RestoreChoice =
  | { snapshot: DriveSnapshot; file?: never }
  | { file: ChosenFile; snapshot?: never };

export type SnapshotDesktop = {
  pickSnapshot: (id: string, engine: string) => Promise<ChosenFile | null>;
  importSnapshot: (
    id: string,
    token: string,
    postgresDatabase?: string,
  ) => Promise<Job>;
  downloadSnapshot: (
    id: string,
    remoteId: string,
    name: string,
    provider?: BackupProvider,
  ) => Promise<Job | null>;
};

const providerLabel = (provider?: BackupProvider) =>
  provider === "cloudflare_r2" ? "Cloudflare R2" : "Google Drive";
const snapshotProvider = (snapshot: Pick<DriveSnapshot, "provider">) =>
  snapshot.provider || "google_drive";
const snapshotRemoteId = (
  snapshot: Pick<DriveSnapshot, "remoteId" | "driveId">,
) => snapshot.remoteId || snapshot.driveId;
const isDriveReady = (drive?: GoogleDriveState) =>
  !!drive?.configured && !!drive.account && !drive.error && !drive.pending;
const isR2Ready = (r2?: CloudflareR2State) =>
  !!r2?.configured && !!r2.verified && !!r2.hasCredentials && !r2.error;

const weekdays = [0, 1, 2, 3, 4, 5, 6];
const showDate = (value: string) =>
  formatDate(value, { dateStyle: "medium", timeStyle: "short" });
const automaticAction = "Atualizando snapshots automáticos";
const errorText = (err: unknown) =>
  err instanceof Error
    ? err.message.replace(/^Error invoking remote method '[^']+': Error: /, "")
    : t("Não foi possível concluir a operação.");

export function DatabaseBackupProviderCard({
  databaseId,
  request,
  onOpenSettings,
}: {
  databaseId: string;
  request: <T>(method: string, path: string, body?: unknown) => Promise<T>;
  onOpenSettings: (provider: BackupProvider) => void;
}) {
  const route = "/api/databases/" + databaseId + "/snapshots";
  const [summary, setSummary] = useState<SnapshotState>();
  const [selected, setSelected] = useState<BackupProvider>("google_drive");
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");

  useEffect(() => {
    let active = true;
    setError("");
    request<SnapshotState>("GET", route + "/status")
      .then((data) => {
        if (!active) return;
        setSummary(data);
        setSelected(data.provider || "google_drive");
        setDirty(false);
      })
      .catch((err: unknown) => {
        if (active) setError(errorText(err));
      });
    return () => {
      active = false;
    };
  }, [route, request]);

  async function save(event: FormEvent) {
    event.preventDefault();
    setSaving(true);
    setError("");
    setNotice("");
    try {
      await request("PUT", route + "/provider", { provider: selected });
      const next = await request<SnapshotState>("GET", route + "/status");
      setSummary(next);
      setSelected(next.provider || "google_drive");
      setDirty(false);
      setNotice(t("Provedor de backup atualizado para este banco de dados."));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setSaving(false);
    }
  }

  const savedProvider: BackupProvider = summary?.provider || "google_drive";
  const changed = dirty && selected !== savedProvider;

  return (
    <form className="project-card snapshots-provider-card" onSubmit={save}>
      <div>
        <strong>{t("Armazenamento dos backups")}</strong>
        <p className="muted">
          {t(
            "Escolha onde os novos snapshots deste banco serão gravados. Alterar o provedor mantém os backups anteriores intactos no destino de origem.",
          )}
        </p>
      </div>
      {!summary ? (
        <div role="status" className="snapshots-provider-loading">
          <Spinner /> {t("Carregando provedores…")}
        </div>
      ) : (
        <ProviderSelector
          value={selected}
          drive={summary.drive}
          r2={summary.r2}
          disabled={saving}
          onChange={(next) => {
            setSelected(next);
            setDirty(true);
            setNotice("");
            setError("");
          }}
          onOpenSettings={onOpenSettings}
        />
      )}
      <ErrorMessage error={error} />
      {notice && (
        <div className="notice" role="status">
          <Check size={16} /> {notice}
        </div>
      )}
      {summary && (
        <div className="snapshots-provider-actions">
          <button
            type="submit"
            className="button primary"
            disabled={saving || !changed}
          >
            {saving && <Spinner />}
            {t("Salvar provedor")}
          </button>
        </div>
      )}
    </form>
  );
}

export function DatabaseSnapshots({
  database,
  engineName,
  request,
  desktop,
  onOpenDriveSettings,
  onOpenProviderSettings,
}: {
  database: { id: string; name: string; engine: string; state: string };
  engineName: string;
  request: <T>(method: string, path: string, body?: unknown) => Promise<T>;
  desktop: SnapshotDesktop;
  onOpenDriveSettings: () => void;
  onOpenProviderSettings?: (provider: BackupProvider) => void;
}) {
  const route = "/api/databases/" + database.id + "/snapshots";
  const openSettings = (provider: BackupProvider) =>
    onOpenProviderSettings
      ? onOpenProviderSettings(provider)
      : onOpenDriveSettings();
  const [summary, setSummary] = useState<SnapshotState>();
  const [list, setList] = useState<DriveSnapshot[]>([]);
  const [listError, setListError] = useState("");
  const [secondaryError, setSecondaryError] = useState("");
  const [loading, setLoading] = useState(true);
  const [refresh, setRefresh] = useState(0);
  const [error, setError] = useState("");
  const [statusError, setStatusError] = useState("");
  const [action, setAction] = useState("");
  const [settings, setSettings] = useState<Schedule>();
  const [settingsProvider, setSettingsProvider] =
    useState<BackupProvider>("google_drive");
  const [recoverable, setRecoverable] = useState<DriveSnapshot[]>();
  const [choice, setChoice] = useState<RestoreChoice>();
  const [deleteTarget, setDeleteTarget] = useState<DriveSnapshot>();
  const [restoreDatabase, setRestoreDatabase] = useState("");
  const [confirmLimit, setConfirmLimit] = useState(false);
  const running = summary?.job?.status === "running";
  const activeProvider: BackupProvider = summary?.provider || "google_drive";
  const driveConnected = isDriveReady(summary?.drive);
  const r2Connected = isR2Ready(summary?.r2);
  const connected =
    activeProvider === "cloudflare_r2" ? r2Connected : driveConnected;
  const anyProviderReady = driveConnected || r2Connected;
  const busy = !!action || running;
  const online = database.state === "running";
  const postgres = database.engine === "postgresql";
  const postgresInstance =
    postgres &&
    (choice?.file?.name || choice?.snapshot?.name)
      ?.toLowerCase()
      .endsWith(".zip");
  const choosePostgresDatabase = postgres && !postgresInstance;
  const terminalJob = running ? "" : summary?.job?.id;
  const driveListKey = summary?.drive.account?.id || "";
  const r2ListKey =
    summary?.r2?.configured && summary.r2.verified && summary.r2.hasCredentials
      ? `${summary.r2.accountId || ""}/${summary.r2.bucket || ""}/${summary.r2.prefix || ""}`
      : "";
  const listKey = [activeProvider, driveListKey, r2ListKey].join("|");
  const hasAnySource = !!driveListKey || !!r2ListKey;
  const configuredSchedule = summary?.schedule;
  const automaticEnabled =
    !!configuredSchedule &&
    configuredSchedule.frequency !== "manual" &&
    !configuredSchedule.paused;
  const activeCount = list.filter(
    (snapshot) => snapshotProvider(snapshot) === activeProvider,
  ).length;

  useEffect(() => {
    let active = true;
    let querying = false;
    async function status() {
      if (querying) return;
      querying = true;
      try {
        const data = await request<SnapshotState>("GET", route + "/status");
        if (active) {
          setSummary(data);
          setStatusError("");
        }
      } catch (err) {
        if (active) setStatusError(errorText(err));
      } finally {
        querying = false;
      }
    }
    void status();
    const timer = window.setInterval(status, 1400);
    return () => {
      active = false;
      window.clearInterval(timer);
    };
  }, [route, request]);

  useEffect(() => {
    if (terminalJob) setRefresh((value) => value + 1);
  }, [terminalJob]);

  useEffect(() => {
    let active = true;
    if (!hasAnySource) {
      setList([]);
      setListError("");
      setSecondaryError("");
      setLoading(false);
      return;
    }
    setLoading(true);
    setListError("");
    setSecondaryError("");
    request<SnapshotState>("GET", route)
      .then((data) => {
        if (!active) return;
        setList(data.snapshots || []);
        setListError(data.listError || "");
        setSecondaryError(data.secondaryListError || "");
      })
      .catch((err: unknown) => {
        if (active) setListError(errorText(err));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [hasAnySource, listKey, refresh, route, request]);

  const run = useCallback(
    async (label: string, operation: () => Promise<void>) => {
      setError("");
      setAction(label);
      try {
        await operation();
      } catch (err) {
        setError(errorText(err));
      } finally {
        setAction("");
      }
    },
    [],
  );

  function showJob(job: Job | null) {
    if (job) setSummary((prev) => prev && { ...prev, job });
  }

  function saveSettings(event?: FormEvent, confirmed = false) {
    event?.preventDefault();
    if (!settings || !summary) return;
    if (settings.limit < summary.schedule.limit && !confirmed) {
      setConfirmLimit(true);
      return;
    }
    void run(t("Salvando configurações"), async () => {
      await request("PUT", route + "/schedule", {
        schedule: settings,
        provider: settingsProvider,
        confirm: confirmed,
      });
      setSettings(undefined);
      setConfirmLimit(false);
      setSummary(await request<SnapshotState>("GET", route + "/status"));
      setRefresh((value) => value + 1);
    });
  }

  function toggleAutomatic() {
    const enabled = !automaticEnabled;
    void run(automaticAction, async () => {
      await request("PUT", route + "/automatic", { enabled });
      setSummary(await request<SnapshotState>("GET", route + "/status"));
    });
  }

  function chooseRestore(next: RestoreChoice) {
    setRestoreDatabase(next.snapshot?.postgresDatabase || "cloudforge");
    setChoice(next);
  }

  function startRestore() {
    if (!choice) return;
    void run(t("Preparando restauração"), async () => {
      showJob(
        choice.file
          ? await desktop.importSnapshot(
              database.id,
              choice.file.token,
              choosePostgresDatabase ? restoreDatabase : undefined,
            )
          : await request<Job>("POST", route + "/restore", {
              provider: snapshotProvider(choice.snapshot),
              remoteId: snapshotRemoteId(choice.snapshot),
              driveId: snapshotRemoteId(choice.snapshot),
              postgresDatabase: choosePostgresDatabase
                ? restoreDatabase
                : undefined,
              confirm: true,
            }),
      );
      setChoice(undefined);
    });
  }

  function startDelete() {
    if (!deleteTarget) return;
    const target = deleteTarget;
    void run(t("Excluindo snapshot"), async () => {
      showJob(
        await request<Job>("POST", route + "/delete", {
          provider: snapshotProvider(target),
          remoteId: snapshotRemoteId(target),
          confirm: true,
        }),
      );
      setDeleteTarget(undefined);
    });
  }

  const activeStatusDescription = !summary
    ? t("Verificando conexão…")
    : activeProvider === "cloudflare_r2"
      ? summary.r2?.verified && summary.r2.bucket
        ? t("Bucket {0}", summary.r2.bucket)
        : summary.r2?.configured
          ? t("Valide a configuração do Cloudflare R2.")
          : t("Nenhum bucket Cloudflare R2 configurado.")
      : summary.drive.account?.email ||
        (summary.drive.account
          ? t("Conta conectada")
          : summary.drive.pending
            ? t("Aguardando autorização no navegador")
            : t("Nenhuma conta Google cadastrada."));
  const activeProviderError =
    activeProvider === "cloudflare_r2"
      ? summary?.r2?.error
      : summary?.drive.error;

  return (
    <section className="snapshots" aria-labelledby="snapshots-heading">
      <header className="snapshots-header">
        <div>
          <h1 id="snapshots-heading">{t("Snapshots do banco de dados")}</h1>
          <p>
            {t(
              "Guarde cópias do {0} no Google Drive ou Cloudflare R2 e recupere os dados quando precisar.",
              database.name,
            )}
          </p>
        </div>
        <div className="snapshots-actions">
          <button
            type="button"
            className="button"
            disabled={!summary || busy}
            onClick={() => {
              setError("");
              setSettings(configuredSchedule);
              setSettingsProvider(activeProvider);
            }}
          >
            <Settings2 size={15} /> {t("Configurações")}
          </button>
          <button
            type="button"
            className="button primary"
            disabled={!connected || !online || busy}
            onClick={() =>
              void run(t("Preparando snapshot"), async () =>
                showJob(await request<Job>("POST", route)),
              )
            }
          >
            <Plus size={17} /> {t("Realizar snapshot")}
          </button>
        </div>
      </header>

      <div className="snapshots-panel">
        <div className="snapshots-status-row">
          {activeProvider === "cloudflare_r2" ? (
            <HardDrive size={19} aria-hidden="true" />
          ) : (
            <Cloud size={19} aria-hidden="true" />
          )}
          <div>
            <strong>{providerLabel(activeProvider)}</strong>
            <p>{activeStatusDescription}</p>
          </div>
          {summary && !connected && (
            <button
              className="button"
              onClick={() => openSettings(activeProvider)}
            >
              {activeProvider === "cloudflare_r2"
                ? t("Abrir configurações do Cloudflare R2")
                : t("Abrir configurações do Google Drive")}
            </button>
          )}
        </div>
        {activeProviderError && <ErrorMessage error={activeProviderError} />}
        <div className="snapshots-status-row snapshots-schedule">
          <CalendarClock size={19} aria-hidden="true" />
          <div>
            <strong>
              {!configuredSchedule
                ? t("Verificando agendamento…")
                : !automaticEnabled
                  ? t("Snapshots automáticos desativados")
                  : configuredSchedule.frequency === "daily"
                    ? t("Snapshots automáticos diários")
                    : t("Snapshots automáticos semanais")}
            </strong>
            <p>
              {configuredSchedule &&
                (!automaticEnabled
                  ? t("Você ainda pode realizar snapshots manuais.")
                  : !connected
                    ? activeProvider === "cloudflare_r2"
                      ? t("Aguardando configuração do Cloudflare R2.")
                      : t("Aguardando uma conta Google Drive.")
                    : configuredSchedule.next
                      ? t(
                          "Próxima execução {0}",
                          showDate(configuredSchedule.next),
                        )
                      : t(
                          "Os horários de execução seguem o fuso do computador.",
                        ))}
              {configuredSchedule?.last && (
                <span className="snapshots-last">
                  {t("Última execução programada")}{" "}
                  {showDate(configuredSchedule.last)}
                </span>
              )}
            </p>
            {postgres && summary && (
              <p>
                {t(
                  "O snapshot inclui todos os bancos de aplicação da instância.",
                )}
              </p>
            )}
          </div>
          <span className="snapshots-count">
            {connected && !loading && !listError
              ? t(
                  "{0} / {1} snapshots",
                  activeCount,
                  summary?.schedule.limit ?? "—",
                )
              : t("Limite de {0} snapshots", summary?.schedule.limit ?? "—")}
          </span>
        </div>
      </div>

      <ErrorMessage error={error || statusError} />
      {(summary?.job || action) && (
        <div
          className={"notice snapshots-job " + (summary?.job?.status || "")}
          role="status"
        >
          {(running || action) && <Spinner />}
          <span>{translateMessage(action || summary?.job?.detail || "")}</span>
          {running && summary?.job?.progress !== undefined && (
            <>
              <progress
                aria-label={t("Progresso da operação")}
                max={100}
                value={summary.job.progress}
              />
              <span>{summary.job.progress}%</span>
            </>
          )}
        </div>
      )}

      <div className="snapshots-list-head">
        <h2>{t("Histórico de snapshots")}</h2>
        <div className="snapshots-actions">
          <button
            className="button"
            disabled={!anyProviderReady || busy}
            onClick={() =>
              void run(t("Buscando backups remotos"), async () =>
                setRecoverable(
                  await request<DriveSnapshot[]>("GET", route + "/recoverable"),
                ),
              )
            }
          >
            <Cloud size={15} /> {t("Outros backups")}
          </button>
          <button
            className="button"
            disabled={!online || busy}
            onClick={() =>
              void run(t("Selecionando arquivo"), async () => {
                const file = await desktop.pickSnapshot(
                  database.id,
                  database.engine,
                );
                if (file) chooseRestore({ file });
              })
            }
          >
            <Upload size={15} /> {t("Importar backup")}
          </button>
          <button
            className="icon-button"
            aria-label={t("Atualizar histórico")}
            title={t("Atualizar histórico")}
            disabled={!hasAnySource || loading}
            onClick={() => setRefresh((value) => value + 1)}
          >
            <RefreshCw size={15} />
          </button>
        </div>
      </div>

      {secondaryError && <ErrorMessage error={secondaryError} />}
      {listError ? (
        <ErrorMessage error={listError} />
      ) : loading || !summary ? (
        <div className="snapshots-empty" role="status">
          <Spinner /> {t("Carregando snapshots…")}
        </div>
      ) : list.length === 0 ? (
        <div className="snapshots-empty">
          <History size={24} aria-hidden="true" />
          <strong>{t("Nenhum snapshot neste banco")}</strong>
          <span>
            {connected
              ? t("Use Realizar snapshot para salvar a primeira versão.")
              : activeProvider === "cloudflare_r2"
                ? t(
                    "Configure e valide o Cloudflare R2 nas configurações do Cloudforge para criar e consultar snapshots.",
                  )
                : t(
                    "Conecte uma conta Google nas configurações do Cloudforge para criar e consultar snapshots.",
                  )}
          </span>
        </div>
      ) : (
        <ol className="snapshots-timeline">
          {list.map((snapshot, index) => {
            const originProvider = snapshotProvider(snapshot);
            const remoteId = snapshotRemoteId(snapshot);
            return (
              <li
                className="snapshots-item"
                key={`${originProvider}:${remoteId}`}
              >
                <div className="snapshots-item-info">
                  <strong>
                    <time dateTime={snapshot.created}>
                      {showDate(snapshot.created)}
                    </time>
                  </strong>
                  {index === 0 && (
                    <span className="snapshots-recent">
                      {t("Mais recente")}
                    </span>
                  )}
                  <span
                    className={"snapshots-provider-badge " + originProvider}
                  >
                    {providerLabel(originProvider)}
                  </span>
                  <div className="snapshots-meta">
                    <span>
                      {snapshot.mode === "automatic"
                        ? t("Automático")
                        : t("Manual")}
                    </span>
                    <span>{bytes(snapshot.size)}</span>
                    <span>
                      {engineName} {snapshot.version}
                      {snapshot.postgresDatabase && (
                        <> · {snapshot.postgresDatabase}</>
                      )}
                    </span>
                  </div>
                  <code title={snapshot.id}>{snapshot.id}</code>
                </div>
                <div className="snapshots-actions">
                  <button
                    className="button"
                    disabled={!online || busy}
                    onClick={() => chooseRestore({ snapshot })}
                  >
                    <RotateCcw size={15} /> {t("Restaurar")}
                  </button>
                  <button
                    className="button"
                    disabled={busy}
                    onClick={() =>
                      void run(t("Selecionando destino"), async () =>
                        showJob(
                          await desktop.downloadSnapshot(
                            database.id,
                            remoteId,
                            snapshot.name,
                            originProvider,
                          ),
                        ),
                      )
                    }
                  >
                    <Download size={15} /> {t("Baixar")}
                  </button>
                  <button
                    className="button danger-quiet"
                    disabled={busy}
                    aria-label={t("Excluir snapshot")}
                    onClick={() => {
                      setError("");
                      setDeleteTarget(snapshot);
                    }}
                  >
                    <Trash2 size={15} /> {t("Excluir")}
                  </button>
                </div>
              </li>
            );
          })}
        </ol>
      )}

      {settings && !confirmLimit && (
        <Modal
          title={t("Configurações de snapshots")}
          className="snapshots-settings-modal"
          onClose={() => setSettings(undefined)}
          closeDisabled={!!action}
        >
          <ScheduleForm
            value={settings}
            change={setSettings}
            provider={settingsProvider}
            changeProvider={setSettingsProvider}
            drive={summary?.drive}
            r2={summary?.r2}
            onOpenSettings={(target) => {
              setSettings(undefined);
              openSettings(target);
            }}
            onSubmit={saveSettings}
            automaticEnabled={
              configuredSchedule?.frequency !== "manual"
                ? automaticEnabled
                : undefined
            }
            onToggleAutomatic={toggleAutomatic}
            toggling={action === automaticAction}
            cancel={() => setSettings(undefined)}
            busy={!!action}
            error={error}
          />
        </Modal>
      )}
      {confirmLimit && settings && (
        <Modal
          title={t("Reduzir o limite de versões")}
          onClose={() => setConfirmLimit(false)}
          closeDisabled={!!action}
        >
          <div className="snapshots-dialog">
            <p>
              {t(
                "Serão mantidos os {0} snapshots mais recentes deste banco em {1}. As versões excedentes serão excluídas do provedor.",
                settings.limit,
                providerLabel(settingsProvider),
              )}
            </p>
            <ErrorMessage error={error} />
            <div className="snapshots-dialog-actions">
              <button
                className="button"
                onClick={() => setConfirmLimit(false)}
                disabled={!!action}
              >
                {t("Voltar")}
              </button>
              <button
                className="button danger"
                disabled={!!action}
                onClick={() => saveSettings(undefined, true)}
              >
                {t("Aplicar limite")}
              </button>
            </div>
          </div>
        </Modal>
      )}
      {deleteTarget && (
        <Modal
          title={t("Excluir snapshot")}
          onClose={() => setDeleteTarget(undefined)}
          closeDisabled={!!action}
        >
          <div className="snapshots-dialog">
            <dl className="snapshots-restore-summary">
              <dt>{t("Backup")}</dt>
              <dd>{deleteTarget.name}</dd>
              <dt>{t("Criado em")}</dt>
              <dd>{showDate(deleteTarget.created)}</dd>
              <dt>{t("Provedor")}</dt>
              <dd>{providerLabel(snapshotProvider(deleteTarget))}</dd>
            </dl>
            <p className="snapshots-danger">
              {t(
                "O snapshot será removido permanentemente do {0}. Esta ação não pode ser desfeita.",
                providerLabel(snapshotProvider(deleteTarget)),
              )}
            </p>
            <ErrorMessage error={error} />
            <div className="snapshots-dialog-actions">
              <button
                className="button"
                disabled={!!action}
                onClick={() => setDeleteTarget(undefined)}
              >
                {t("Cancelar")}
              </button>
              <button
                className="button danger"
                disabled={busy}
                onClick={startDelete}
              >
                {!!action && <Spinner />}
                {t("Confirmar exclusão")}
              </button>
            </div>
          </div>
        </Modal>
      )}
      {recoverable && !choice && (
        <Modal
          title={t("Outros backups disponíveis")}
          wide
          onClose={() => setRecoverable(undefined)}
        >
          <div className="snapshots-dialog">
            <p>
              {t(
                "Selecione um snapshot de {0} de outro banco ou instalação para restaurar em {1}.",
                engineName,
                database.name,
              )}
            </p>
            {recoverable.length === 0 ? (
              <p>
                {t(
                  "Nenhum backup compatível encontrado nos provedores configurados.",
                )}
              </p>
            ) : (
              <ul className="snapshots-recovery">
                {recoverable.map((snapshot) => {
                  const originProvider = snapshotProvider(snapshot);
                  const remoteId = snapshotRemoteId(snapshot);
                  return (
                    <li key={`${originProvider}:${remoteId}`}>
                      <div>
                        <strong>
                          {showDate(snapshot.created)} · {bytes(snapshot.size)}
                        </strong>{" "}
                        <span
                          className={
                            "snapshots-provider-badge " + originProvider
                          }
                        >
                          {providerLabel(originProvider)}
                        </span>
                        <p>
                          {snapshot.machine} · {engineName} {snapshot.version}
                          {snapshot.postgresDatabase && (
                            <> · {snapshot.postgresDatabase}</>
                          )}
                        </p>
                        <code title={snapshot.databaseId}>
                          {snapshot.databaseId}
                        </code>
                      </div>
                      <button
                        className="button"
                        disabled={!online || busy}
                        onClick={() => chooseRestore({ snapshot })}
                      >
                        {t("Selecionar")}
                      </button>
                    </li>
                  );
                })}
              </ul>
            )}
          </div>
        </Modal>
      )}
      {choice && (
        <Modal
          title={t("Confirmar restauração")}
          onClose={() => setChoice(undefined)}
          closeDisabled={!!action}
        >
          <div className="snapshots-dialog">
            <dl className="snapshots-restore-summary">
              <dt>{t("Backup")}</dt>
              <dd>{choice.file ? choice.file.name : choice.snapshot.name}</dd>
              {choice.snapshot && (
                <>
                  <dt>{t("Criado em")}</dt>
                  <dd>{showDate(choice.snapshot.created)}</dd>
                  <dt>{t("Identificador")}</dt>
                  <dd>
                    <code>{choice.snapshot.id}</code>
                  </dd>
                  <dt>{t("Origem")}</dt>
                  <dd>{providerLabel(snapshotProvider(choice.snapshot))}</dd>
                </>
              )}
              <dt>
                {postgres ? t("Instância de destino") : t("Banco de destino")}
              </dt>
              <dd>
                {database.name} · {engineName}
              </dd>
            </dl>
            {choosePostgresDatabase && (
              <label className="snapshots-destination">
                {t("Banco PostgreSQL de destino")}
                <input
                  value={restoreDatabase}
                  onChange={(event) => setRestoreDatabase(event.target.value)}
                  maxLength={63}
                  disabled={busy}
                  required
                />
              </label>
            )}
            <p className="snapshots-danger">
              {postgresInstance
                ? t(
                    "Cada banco incluído no snapshot será recriado com seu nome original. Bancos de mesmo nome serão substituídos. Encerre as conexões com esses bancos antes de restaurar.",
                  )
                : t(
                    "A restauração pode substituir objetos e dados existentes. Objetos ausentes do backup podem permanecer no destino.",
                  )}
              {database.engine !== "postgresql" &&
                t(
                  " Se a operação falhar, algumas alterações podem permanecer.",
                )}
              {choice.file &&
                t(" Importe somente arquivos de uma origem confiável.")}
            </p>
            <ErrorMessage error={error} />
            <div className="snapshots-dialog-actions">
              <button
                className="button"
                disabled={!!action}
                onClick={() => setChoice(undefined)}
              >
                {t("Cancelar")}
              </button>
              <button
                className="button danger"
                disabled={
                  busy ||
                  !online ||
                  (choosePostgresDatabase && !restoreDatabase)
                }
                onClick={() => {
                  startRestore();
                  setRecoverable(undefined);
                }}
              >
                {t("Confirmar restauração")}
              </button>
            </div>
          </div>
        </Modal>
      )}
    </section>
  );
}

function ProviderSelector({
  value,
  drive,
  r2,
  disabled,
  onChange,
  onOpenSettings,
}: {
  value: BackupProvider;
  drive?: GoogleDriveState;
  r2?: CloudflareR2State;
  disabled?: boolean;
  onChange: (provider: BackupProvider) => void;
  onOpenSettings?: (provider: BackupProvider) => void;
}) {
  const driveOk = isDriveReady(drive);
  const r2Ok = isR2Ready(r2);
  const options: {
    id: BackupProvider;
    title: string;
    detail: string;
    available: boolean;
    disabledReason?: string;
  }[] = [
    {
      id: "google_drive",
      title: "Google Drive",
      detail: driveOk
        ? drive?.account?.email || t("Conta conectada")
        : drive?.pending
          ? t("Aguardando autorização no navegador")
          : t("Nenhuma conta Google conectada"),
      available: true,
    },
    {
      id: "cloudflare_r2",
      title: "Cloudflare R2",
      detail: r2Ok
        ? t("Bucket {0}", r2?.bucket || "")
        : r2?.configured
          ? t("Validação pendente em Configurações")
          : t("Não configurado"),
      available: r2Ok || value === "cloudflare_r2",
      disabledReason: t("Configure e teste o Cloudflare R2 em Configurações."),
    },
  ];

  return (
    <div
      className="snapshots-provider-options"
      role="radiogroup"
      aria-label={t("Provedor de armazenamento")}
    >
      {options.map((option) => (
        <label
          key={option.id}
          className={
            "snapshots-provider-option" +
            (value === option.id ? " is-selected" : "") +
            (!option.available ? " is-disabled" : "")
          }
        >
          <input
            type="radio"
            name="snapshot-provider"
            value={option.id}
            checked={value === option.id}
            disabled={disabled || !option.available}
            onChange={() => onChange(option.id)}
          />
          <div>
            <strong>{option.title}</strong>
            <small>
              {option.available ? option.detail : option.disabledReason}
            </small>
          </div>
          {!option.available && onOpenSettings && (
            <button
              type="button"
              className="text-button"
              disabled={disabled}
              onClick={(event) => {
                event.preventDefault();
                onOpenSettings(option.id);
              }}
            >
              {t("Configurar")}
            </button>
          )}
        </label>
      ))}
    </div>
  );
}

function ScheduleForm({
  value,
  change,
  provider,
  changeProvider,
  drive,
  r2,
  onOpenSettings,
  onSubmit,
  automaticEnabled,
  onToggleAutomatic,
  toggling,
  cancel,
  busy,
  error,
}: {
  value: Schedule;
  change: (next: Schedule) => void;
  provider: BackupProvider;
  changeProvider: (next: BackupProvider) => void;
  drive?: GoogleDriveState;
  r2?: CloudflareR2State;
  onOpenSettings: (provider: BackupProvider) => void;
  onSubmit: (event: FormEvent) => void;
  automaticEnabled?: boolean;
  onToggleAutomatic: () => void;
  toggling: boolean;
  cancel: () => void;
  busy: boolean;
  error: string;
}) {
  function changeCount(count: number) {
    if (!Number.isInteger(count) || count < 1 || count > 1440) return;
    const times = value.times.slice(0, count);
    const existing = new Set(times);
    for (let minute = 0; times.length < count; minute++) {
      const hour = String(Math.floor(minute / 60)).padStart(2, "0");
      const withinHour = String(minute % 60).padStart(2, "0");
      const clock = hour + ":" + withinHour;
      if (!existing.has(clock)) times.push(clock);
    }
    change({ ...value, times });
  }

  return (
    <form className="snapshots-settings" onSubmit={onSubmit}>
      {automaticEnabled !== undefined && (
        <div className="snapshots-automatic">
          <div>
            <strong>{t("Snapshots automáticos")}</strong>
            <small role="status">
              {automaticEnabled ? t("Ativados") : t("Desativados")}.{" "}
              {t(
                "Seus horários ficam salvos e os snapshots manuais continuam disponíveis.",
              )}
            </small>
          </div>
          <button
            type="button"
            className="button"
            onClick={onToggleAutomatic}
            disabled={busy}
          >
            {toggling && <Spinner />}
            {automaticEnabled
              ? t("Desativar automáticos")
              : t("Reativar automáticos")}
          </button>
        </div>
      )}
      <fieldset className="snapshots-settings-fields" disabled={busy}>
        <fieldset>
          <legend>{t("Provedor de armazenamento")}</legend>
          <ProviderSelector
            value={provider}
            drive={drive}
            r2={r2}
            disabled={busy}
            onChange={changeProvider}
            onOpenSettings={onOpenSettings}
          />
          <small className="snapshots-provider-hint">
            {t(
              "Novos backups serão salvos no provedor selecionado. Backups anteriores permanecem no provedor de origem.",
            )}
          </small>
        </fieldset>
        <div className="snapshots-frequency">
          <label>
            {t("Frequência")}
            <select
              value={value.frequency}
              onChange={(event) => {
                const frequency = event.target.value as Schedule["frequency"];
                change({
                  ...value,
                  frequency,
                  times: value.times.length ? value.times : ["03:00"],
                });
              }}
            >
              <option value="manual">{t("Somente manual")}</option>
              <option value="daily">{t("Diariamente")}</option>
              <option value="weekly">{t("Semanalmente")}</option>
            </select>
          </label>
          {value.frequency !== "manual" && (
            <label>
              {t("Snapshots por dia")}
              <input
                type="number"
                min={1}
                max={1440}
                value={value.times.length}
                onChange={(event) => changeCount(event.target.valueAsNumber)}
                required
              />
            </label>
          )}
        </div>
        {value.frequency === "weekly" && (
          <fieldset>
            <legend>{t("Dias da semana")}</legend>
            <div className="snapshots-weekdays">
              {weekdays.map((index) => (
                <label
                  key={new Intl.DateTimeFormat(getLocale(), {
                    weekday: "short",
                    timeZone: "UTC",
                  }).format(Date.UTC(2024, 0, index + 7))}
                >
                  <input
                    type="checkbox"
                    checked={value.days.includes(index)}
                    onChange={(event) =>
                      change({
                        ...value,
                        days: event.target.checked
                          ? [...value.days, index]
                          : value.days.filter((v) => v !== index),
                      })
                    }
                  />
                  {new Intl.DateTimeFormat(getLocale(), {
                    weekday: "short",
                    timeZone: "UTC",
                  }).format(Date.UTC(2024, 0, index + 7))}
                </label>
              ))}
            </div>
          </fieldset>
        )}
        {value.frequency !== "manual" && (
          <fieldset>
            <legend>
              {t("Horários")} <span>{t("Fuso do computador")}</span>
            </legend>
            <div className="snapshots-times">
              {value.times.map((clock, index) => (
                <input
                  key={index}
                  type="time"
                  required
                  value={clock}
                  aria-label={t("Horário {0}", index + 1)}
                  onChange={(event) => {
                    const times = [...value.times];
                    times[index] = event.target.value;
                    change({ ...value, times });
                  }}
                />
              ))}
            </div>
          </fieldset>
        )}
        <label className="snapshots-retention">
          <span>
            {t("Versões a manter")}
            <small>{t("De 1 a 50 snapshots")}</small>
          </span>
          <input
            type="number"
            min={1}
            max={50}
            step={1}
            value={value.limit || ""}
            onChange={(event) =>
              change({ ...value, limit: event.target.valueAsNumber })
            }
            required
          />
        </label>
      </fieldset>
      <ErrorMessage error={error} />
      <div className="form-footer">
        <button
          type="button"
          className="button"
          disabled={busy}
          onClick={cancel}
        >
          {t("Cancelar")}
        </button>
        <button type="submit" className="button primary" disabled={busy}>
          {busy && !toggling && <Spinner />}
          {busy && !toggling
            ? t("Salvando configurações…")
            : t("Salvar configurações")}
        </button>
      </div>
    </form>
  );
}
