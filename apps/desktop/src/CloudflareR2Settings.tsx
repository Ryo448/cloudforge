import { formatDate, t } from "../../../packages/ui/i18n";
import { useEffect, useRef, useState, type FormEvent } from "react";
import {
  Check,
  Cloud,
  FlaskConical,
  HardDrive,
  Pencil,
  Trash2,
} from "lucide-react";
import type { CloudflareR2State } from "../../../packages/shared-types";
import { ErrorMessage, Modal, Spinner } from "../../../packages/ui";
import { api, message } from "./api";

const endpoint = "/api/snapshots/r2";
const getStatus = () => api<CloudflareR2State>("GET", endpoint);
const defaultEndpointFor = (accountId: string) =>
  accountId.trim()
    ? `https://${accountId.trim()}.r2.cloudflarestorage.com`
    : "";

export function CloudflareR2Settings({
  focusOnMount,
}: {
  focusOnMount: boolean;
}) {
  const [r2, setR2] = useState<CloudflareR2State>();
  const [busy, setBusy] = useState<"" | "save" | "test" | "remove">("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [editing, setEditing] = useState(false);
  const [confirmRemove, setConfirmRemove] = useState(false);

  const [accountId, setAccountId] = useState("");
  const [bucket, setBucket] = useState("");
  const [r2Endpoint, setR2Endpoint] = useState("");
  const [accessKeyId, setAccessKeyId] = useState("");
  const [secretAccessKey, setSecretAccessKey] = useState("");
  const [region, setRegion] = useState("auto");
  const [prefix, setPrefix] = useState("");
  const heading = useRef<HTMLHeadingElement>(null);

  useEffect(() => {
    if (!focusOnMount) return;
    const frame = requestAnimationFrame(() => {
      heading.current?.focus({ preventScroll: true });
      heading.current?.scrollIntoView({ block: "center" });
    });
    return () => cancelAnimationFrame(frame);
  }, [focusOnMount]);

  async function load() {
    setError("");
    try {
      const next = await getStatus();
      setR2(next);
    } catch (err) {
      setError(message(err));
    }
  }

  useEffect(() => {
    void load();
  }, []);

  function startEditing(current?: CloudflareR2State) {
    setAccountId(current?.accountId ?? "");
    setBucket(current?.bucket ?? "");
    setR2Endpoint(
      current?.endpoint || defaultEndpointFor(current?.accountId ?? ""),
    );
    setAccessKeyId("");
    setSecretAccessKey("");
    setRegion(current?.region || "auto");
    setPrefix(current?.prefix ?? "");
    setError("");
    setNotice("");
    setEditing(true);
  }

  function handleAccountIdChange(nextAccountId: string) {
    const previousDefault = defaultEndpointFor(accountId);
    setAccountId(nextAccountId);
    if (!r2Endpoint.trim() || r2Endpoint === previousDefault) {
      setR2Endpoint(defaultEndpointFor(nextAccountId));
    }
  }

  function formPayload() {
    return {
      accountId: accountId.trim(),
      bucket: bucket.trim(),
      endpoint: r2Endpoint.trim() || defaultEndpointFor(accountId),
      accessKeyId: accessKeyId.trim(),
      secretAccessKey: secretAccessKey.trim(),
      region: region.trim() || "auto",
      prefix: prefix.trim(),
    };
  }

  async function testConnection(useFormValues: boolean) {
    setBusy("test");
    setError("");
    setNotice("");
    try {
      const payload = useFormValues
        ? formPayload()
        : {
            accountId: "",
            bucket: "",
            endpoint: "",
            accessKeyId: "",
            secretAccessKey: "",
            region: "",
            prefix: "",
          };
      const next = await api<CloudflareR2State>(
        "POST",
        endpoint + "/test",
        payload,
      );
      if (useFormValues) {
        if (r2?.configured) {
          setR2(next);
        }
      } else {
        setR2(next);
      }
      setNotice(
        t(
          "Conexão com o Cloudflare R2 verificada com sucesso (leitura, gravação e exclusão no bucket confirmadas).",
        ),
      );
    } catch (err) {
      setError(message(err));
      if (!useFormValues) {
        try {
          setR2(await getStatus());
        } catch {
          // Keep current error feedback visible.
        }
      }
    } finally {
      setBusy("");
    }
  }

  async function save(event: FormEvent) {
    event.preventDefault();
    setBusy("save");
    setError("");
    setNotice("");
    try {
      const next = await api<CloudflareR2State>("PUT", endpoint, formPayload());
      setR2(next);
      setAccessKeyId("");
      setSecretAccessKey("");
      setEditing(false);
      setNotice(t("Configuração do Cloudflare R2 salva e validada."));
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy("");
    }
  }

  async function remove() {
    setBusy("remove");
    setError("");
    setNotice("");
    try {
      await api("DELETE", endpoint);
      setR2(await getStatus());
      setAccessKeyId("");
      setSecretAccessKey("");
      setEditing(false);
      setConfirmRemove(false);
      setNotice(t("Configuração do Cloudflare R2 removida deste computador."));
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy("");
    }
  }

  const showForm = r2 && (!r2.configured || editing);
  const credentialsOptional = Boolean(r2?.hasCredentials && editing);
  const statusDescription = !r2
    ? error
      ? t("Estado da configuração indisponível.")
      : t("Verificando configuração…")
    : r2.configured
      ? `${r2.bucket} · ${r2.endpoint}${
          r2.lastTestedAt
            ? ` · ${t(
                "Testado em {0}",
                formatDate(r2.lastTestedAt, {
                  dateStyle: "short",
                  timeStyle: "short",
                }),
              )}`
            : ""
        }`
      : t("Nenhum bucket Cloudflare R2 configurado.");

  return (
    <section
      className="settings-section"
      aria-labelledby="settings-cloudflare-r2"
    >
      <div className="section-heading">
        <h2 id="settings-cloudflare-r2" ref={heading} tabIndex={-1}>
          Cloudflare R2
        </h2>
        {r2?.configured && !editing && (
          <div className="actions">
            <button
              className="button"
              type="button"
              disabled={!!busy}
              onClick={() => void testConnection(false)}
            >
              {busy === "test" ? <Spinner /> : <FlaskConical size={15} />}
              {t("Testar conexão")}
            </button>
            <button
              className="button"
              type="button"
              disabled={!!busy}
              onClick={() => startEditing(r2)}
            >
              <Pencil size={15} /> {t("Editar")}
            </button>
          </div>
        )}
      </div>
      <p className="muted">
        {t(
          "Configure um bucket S3 compatível do Cloudflare R2 como alternativa ao Google Drive para armazenar os snapshots dos bancos de dados.",
        )}
      </p>
      <div className="setting-row">
        <div role="status">
          <strong>
            {r2?.configured && r2.verified
              ? t("Bucket conectado e validado")
              : r2?.configured
                ? t("Validação pendente")
                : t("Armazenamento S3 compatível")}
          </strong>
          <p className="muted">{statusDescription}</p>
        </div>
        {!r2 && error ? (
          <button
            className="button"
            disabled={!!busy}
            onClick={() => void load()}
          >
            {t("Tentar novamente")}
          </button>
        ) : r2?.configured && !editing ? (
          <button
            className="button danger-quiet"
            type="button"
            disabled={!!busy}
            onClick={() => {
              setError("");
              setConfirmRemove(true);
            }}
          >
            <Trash2 size={15} /> {t("Remover")}
          </button>
        ) : (
          <HardDrive size={20} aria-hidden="true" />
        )}
      </div>
      <ErrorMessage error={error || (!editing ? r2?.error : "") || ""} />
      {notice && (
        <div className="notice" role="status">
          <Check size={17} />
          {notice}
        </div>
      )}
      {showForm && (
        <form className="narrow-form" onSubmit={save}>
          <p className="muted">
            {t(
              "As chaves de acesso são armazenadas no cofre do sistema operacional e nunca são exibidas novamente.",
            )}
          </p>
          <div className="form-grid">
            <label>
              {t("Account ID")}
              <input
                value={accountId}
                onChange={(e) => handleAccountIdChange(e.target.value)}
                spellCheck={false}
                autoComplete="off"
                maxLength={128}
                placeholder="ex.: a1b2c3d4e5f6"
                disabled={!!busy}
                required
              />
            </label>
            <label>
              {t("Nome do bucket")}
              <input
                value={bucket}
                onChange={(e) => setBucket(e.target.value)}
                spellCheck={false}
                autoComplete="off"
                maxLength={63}
                placeholder="cloudforge-backups"
                disabled={!!busy}
                required
              />
            </label>
          </div>
          <label>
            {t("Endpoint do Cloudflare R2")}
            <input
              type="url"
              value={r2Endpoint}
              onChange={(e) => setR2Endpoint(e.target.value)}
              spellCheck={false}
              autoComplete="off"
              maxLength={256}
              placeholder="https://<account-id>.r2.cloudflarestorage.com"
              disabled={!!busy}
              required
            />
          </label>
          <div className="form-grid">
            <label>
              {t("Access Key ID")}
              <input
                type="password"
                value={accessKeyId}
                onChange={(e) => setAccessKeyId(e.target.value)}
                autoComplete="off"
                maxLength={256}
                placeholder={
                  credentialsOptional
                    ? t("Mantido no cofre se vazio")
                    : undefined
                }
                disabled={!!busy}
                required={!credentialsOptional}
              />
            </label>
            <label>
              {t("Secret Access Key")}
              <input
                type="password"
                value={secretAccessKey}
                onChange={(e) => setSecretAccessKey(e.target.value)}
                autoComplete="off"
                maxLength={512}
                placeholder={
                  credentialsOptional
                    ? t("Mantida no cofre se vazia")
                    : undefined
                }
                disabled={!!busy}
                required={!credentialsOptional}
              />
            </label>
          </div>
          <div className="form-grid">
            <label>
              {t("Região")}
              <input
                value={region}
                onChange={(e) => setRegion(e.target.value)}
                spellCheck={false}
                autoComplete="off"
                maxLength={64}
                placeholder="auto"
                disabled={!!busy}
              />
            </label>
            <label>
              {t("Prefixo no bucket (opcional)")}
              <input
                value={prefix}
                onChange={(e) => setPrefix(e.target.value)}
                spellCheck={false}
                autoComplete="off"
                maxLength={256}
                placeholder="backups"
                disabled={!!busy}
              />
            </label>
          </div>
          <div className="actions">
            {editing && (
              <button
                className="button"
                type="button"
                disabled={!!busy}
                onClick={() => {
                  setEditing(false);
                  setAccessKeyId("");
                  setSecretAccessKey("");
                  setError("");
                }}
              >
                {t("Cancelar")}
              </button>
            )}
            <button
              className="button"
              type="button"
              disabled={!!busy}
              onClick={() => void testConnection(true)}
            >
              {busy === "test" ? <Spinner /> : <FlaskConical size={15} />}
              {t("Testar conexão")}
            </button>
            <button className="button primary" type="submit" disabled={!!busy}>
              {busy === "save" ? <Spinner /> : <Cloud size={15} />}
              {t("Testar e salvar")}
            </button>
          </div>
        </form>
      )}
      {confirmRemove && (
        <Modal
          title={t("Remover configuração do Cloudflare R2")}
          onClose={() => setConfirmRemove(false)}
          closeDisabled={!!busy}
        >
          <p>
            {t(
              "Os snapshots já armazenados permanecerão no bucket. Novos backups configurados para o Cloudflare R2 ficarão suspensos até uma nova configuração.",
            )}
          </p>
          <ErrorMessage error={error} />
          <div className="form-footer">
            <button
              className="button"
              disabled={!!busy}
              onClick={() => setConfirmRemove(false)}
            >
              {t("Cancelar")}
            </button>
            <button
              className="button danger"
              disabled={!!busy}
              onClick={() => void remove()}
            >
              {busy === "remove" && <Spinner />}
              {t("Remover configuração")}
            </button>
          </div>
        </Modal>
      )}
    </section>
  );
}
