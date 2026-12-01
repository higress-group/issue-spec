import { useMutation, useQuery } from "@tanstack/react-query";
import type { TFunction } from "i18next";
import { ArrowRight, KeyRound } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Link, useSearchParams } from "react-router-dom";
import { ErrorNotice, Loading, Panel } from "../app/components";
import { apiRequest, isApiProblem } from "../lib/api/client";
import { api } from "../lib/api/resources";
import { queryKeys } from "./session";

const methodsPath = "/api/v1/login-methods";
const connectionPath = "/api/v1/account-connection";
type Method = { id: string; provider: string; subject: string; account?: string };
type Identity = { name: string; account: string; subject?: string };
type Flow = {
  view: string; revision: number; stage: string; mode: string;
  source: Identity; target: Identity; login: string; providers: string[]; remove?: Method;
};

function accountLabel(t: TFunction, account?: string, subject?: string) {
  if (account && account !== subject) return account;
  return subject ? t("connections.identifier", { id: subject }) : "";
}

function useProviders() {
  return useQuery({ queryKey: queryKeys.providers, queryFn: ({ signal }) => api.providers(signal) });
}

function useLoginMethods(enabled: boolean) {
  return useQuery({ queryKey: ["login-methods"], queryFn: ({ signal }) => apiRequest<{ login: string; methods: Method[] }>(methodsPath, { signal }), enabled });
}

export function LoginMethodsLink({ variant = "link" }: { variant?: "link" | "card" }) {
  const { t, i18n } = useTranslation();
  const providers = useProviders();
  const enabled = (providers.data?.providers.length ?? 0) > 1;
  const methods = useLoginMethods(enabled && variant === "card");
  if (!enabled) return null;
  if (variant === "link") return <Link className="text-link" to="/settings/login-methods">{t("connections.title")}</Link>;

  const names = [...new Set(methods.data?.methods.map((method) => method.provider))];
  return <section className="panel account-login-methods" aria-labelledby="account-login-methods-title">
    <span className="login-methods-icon" aria-hidden="true"><KeyRound size={23} /></span>
    <div>
      <h2 id="account-login-methods-title">{t("connections.title")}</h2>
      <p>{names.length ? t("connections.linkedProviders", { providers: new Intl.ListFormat(i18n.resolvedLanguage).format(names) }) : t("connections.manageHelp")}</p>
    </div>
    <Link className="button primary" to="/settings/login-methods">{t("connections.manage")}<ArrowRight size={16} aria-hidden="true" /></Link>
  </section>;
}

function useAction(path: string) {
  return useMutation({
    mutationFn: (body: object) => apiRequest<{ redirect: string }>(path, { method: "POST", body }),
    onSuccess: ({ redirect }) => window.location.assign(redirect),
  });
}

export function LoginMethodsPage() {
  const { t } = useTranslation();
  const providers = useProviders();
  const enabled = (providers.data?.providers.length ?? 0) > 1;
  const methods = useLoginMethods(enabled);
  const action = useAction(methodsPath);
  if (providers.isLoading || methods.isLoading) return <Loading />;
  if (providers.error || methods.error) return <ErrorNotice error={providers.error ?? methods.error} />;
  if (!enabled || !methods.data) return <Link to="/settings/account">{t("connections.back")}</Link>;
  const bound = methods.data.methods;
  const active = bound.filter((m) => providers.data?.providers.some((p) => p.name === m.provider));
  const hasOther = providers.data?.providers.some((p) => !bound.some((m) => m.provider === p.name));
  return <div className="page"><Panel title={t("connections.title")} description={t("connections.signedIn", { login: methods.data.login })}>
    <ul className="bound-methods">{bound.map((m) => {
      const retained = active.find((other) => other.id !== m.id);
      const account = accountLabel(t, m.account, m.subject);
      const duplicate = m.account && m.account !== m.subject && bound.some((other) => other.id !== m.id && m.provider === other.provider && m.account === other.account);
      return <li key={m.id}>
        <div><strong>{m.provider}</strong><span>{account}</span>{duplicate && <small>{t("connections.identifier", { id: m.subject })}</small>}</div>
        {retained && <button className="button secondary small" disabled={action.isPending}
          aria-label={t("connections.remove", { provider: m.provider, account: duplicate ? `${account} · ${m.subject}` : account })}
          onClick={() => action.mutate({ action: "unlink", provider: retained.provider, remove: m.id })}>{t("connections.removeAction")}</button>}
      </li>;
    })}</ul>
    {hasOther && <><p>{t("connections.verifyCurrent")}</p><div className="button-row">{active.map((m) =>
      <button className="button secondary" disabled={action.isPending} key={m.id} onClick={() => action.mutate({ action: "add", provider: m.provider })}>{t("connections.add", { provider: m.provider })}</button>)}</div></>}
  </Panel>
    {bound.length === 1 && active.length === 1 && <Panel title={t("connections.moveTitle")} description={t("connections.moveHelp")}>
      <button className="button secondary" disabled={action.isPending} onClick={() => action.mutate({ action: "migrate", provider: active[0].provider })}>{t("connections.moveStart")}</button>
    </Panel>}
    {action.error && <ErrorNotice error={action.error} />}
    <Link className="text-link" to="/settings/account">{t("connections.back")}</Link>
  </div>;
}

export function AccountConnectionPage() {
  const { t } = useTranslation();
  const [params] = useSearchParams();
  const flow = useQuery({ queryKey: ["account-connection"], queryFn: ({ signal }) => apiRequest<Flow>(connectionPath, { signal }), retry: false });
  const action = useAction(connectionPath);
  const f = flow.data;
  const act = (name: string, provider?: string) => f && action.mutate({ action: name, provider, view: f.view, revision: f.revision });
  if (flow.isLoading) return <Loading />;
  if (!f || flow.error) return <div className="public-narrow"><Panel title={t("connections.expired")}><Link to="/login">{t("connections.signIn")}</Link></Panel></div>;
  const proofFailed = params.has("error");
  const identity = (p: Identity) => [p.name, accountLabel(t, p.account, p.subject)].filter(Boolean).join(" · ");
  return <div className="public-narrow"><Panel title={t(f.mode === "migrate" ? "connections.moveTitle" : "connections.title")}>
    {proofFailed ? <p role="alert">{t("connections.proofFailed")}</p> : <>
      {f.stage === "choose" && <p>{t("connections.newIdentity", { identity: identity(f.source) })}</p>}
      {f.stage === "select" && <p>{t(f.mode === "add" ? "connections.chooseNew" : "connections.chooseExisting")}</p>}
      {(f.stage === "choose" || f.stage === "select") && <div className="button-row">{f.providers.map((p) =>
        <button className="button primary" key={p} disabled={action.isPending} onClick={() => act("verify", p)}>{t(f.mode === "add" ? "connections.verify" : "connections.linkExisting", { provider: p })}</button>)}
        {f.stage === "choose" && <button className="button secondary" disabled={action.isPending} onClick={() => act("create")}>{t("connections.create")}</button>}
      </div>}
      {f.stage === "confirm" && <><p>{t(f.mode === "unlink" ? "connections.confirmRemove" : f.mode === "migrate" ? "connections.confirmMove" : "connections.confirmLink", { identity: f.mode === "unlink" && f.remove ? [f.remove.provider, accountLabel(t, f.remove.account, f.remove.subject)].join(" · ") : identity(f.source), target: identity(f.target), login: f.login })}</p>
        {f.mode === "unlink" && f.remove?.account && f.remove.account !== f.remove.subject && <details className="method-identifier"><summary>{t("connections.viewIdentifier")}</summary><code>{f.remove.subject}</code></details>}
        <button className="button primary" disabled={action.isPending} onClick={() => act("confirm")}>{t("connections.confirm")}</button></>}
    </>}
    {action.error && (isApiProblem(action.error) && action.error.problem.status === 409 ? <p role="alert">{t("connections.conflict")}</p> : <ErrorNotice error={action.error} />)}
    <p><button className="button secondary" disabled={action.isPending} onClick={() => act("cancel")}>{t("connections.cancel")}</button></p>
  </Panel></div>;
}
