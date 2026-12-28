import { useMemo, useState } from "react";
import { createFileRoute } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { useFieldArray, useForm } from "react-hook-form";
import { zodResolver } from "@hookform/resolvers/zod";
import { z } from "zod";
import { Plus, RefreshCw, RotateCcw, Scale, Square, Trash2 } from "lucide-react";
import { api, unwrap, type Schemas } from "@/api/client";
import { accountsQuery, keys, modelsQuery, overviewQuery, pricesQuery, quotaCalibrationsQuery, quotaWeightsQuery, settingsQuery } from "@/api/queries";
import { PageHeader } from "@/components/PageHeader";
import { AdminTokens } from "@/components/AdminTokens";
import { Section } from "@/components/Section";
import { ErrorBox } from "@/components/Feedback";
import { Button } from "@/components/ui/button";
import { Input, NativeSelect, Textarea } from "@/components/ui/input";
import { Field } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { useApiMutation } from "@/lib/mutations";
import { DURATION_FACTORS, formatDateTime, formatDuration, formatUSD, microToInput, parseUSD, toDuration, type DurationUnit } from "@/lib/format";

export const Route = createFileRoute("/_app/admin/settings")({
  loader: ({ context: { queryClient } }) => queryClient.ensureQueryData(settingsQuery),
  component: AdminSettings,
});

type Settings = Schemas["Settings"];
type NumKey = { [K in keyof Settings]: Settings[K] extends number ? K : never }[keyof Settings];

/** How a numeric setting is typed in and shown. Durations are stored in `base` units. */
type Spec =
  | { key: NumKey; kind: "usd" }
  | { key: NumKey; kind: "int"; min?: number; max?: number }
  | { key: NumKey; kind: "float"; min?: number; max?: number; step?: string }
  | { key: NumKey; kind: "duration"; base: "s" | "min" | "h" };

const UNITS: DurationUnit[] = ["s", "min", "h", "d"];
const BASE_SECONDS = { s: 1, min: 60, h: 3600 } as const;

function useSave() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  return useApiMutation({
    mutationFn: (patch: Schemas["SettingsPatch"]) => unwrap(api.PATCH("/admin/settings", { body: patch })),
    success: t("adminSettings.saved"),
    onSuccess: (s) => {
      qc.setQueryData(keys.settings, s);
      void qc.invalidateQueries({ queryKey: keys.availability });
      void qc.invalidateQueries({ queryKey: keys.pricing });
    },
  });
}

/** A group of numeric settings as one form; only changed fields are sent. */
function NumberGroup({ n, title, settings, specs, note }: { n: number; title: string; settings: Settings; specs: Spec[]; note?: string }) {
  const { t } = useTranslation();
  const save = useSave();
  const initial = useMemo(() => {
    const v: Record<string, string> = {};
    for (const s of specs) {
      const raw = settings[s.key];
      if (s.kind === "usd") v[s.key] = microToInput(raw);
      else if (s.kind === "duration") {
        const d = toDuration(raw * BASE_SECONDS[s.base]);
        v[s.key] = String(d.value);
        v[`${s.key}__unit`] = d.unit;
      } else v[s.key] = String(raw);
    }
    return v;
  }, [settings, specs]);
  const schema = z.record(z.string(), z.string()).superRefine((vals, ctx) => {
    for (const s of specs) {
      const v = (vals[s.key] ?? "").trim();
      const bad = (message: string) => ctx.addIssue({ code: "custom", path: [s.key], message });
      if (s.kind === "usd") {
        if (!Number.isFinite(parseUSD(v)) || parseUSD(v) < 0) bad(t("validation.amountNonNegative"));
      } else if (s.kind === "int" || s.kind === "duration") {
        if (!/^\d+(\.\d+)?$/.test(v)) bad(t("validation.nonNegative"));
        else if (s.kind === "int" && !/^\d+$/.test(v)) bad(t("validation.nonNegativeInt"));
        else if (s.kind === "int" && ((s.min !== undefined && Number(v) < s.min) || (s.max !== undefined && Number(v) > s.max))) bad(t("validation.between", { min: s.min ?? 0, max: s.max ?? "∞" }));
      } else if (s.kind === "float") {
        if (!/^\d+(\.\d+)?$/.test(v)) bad(t("validation.nonNegative"));
        else if ((s.min !== undefined && Number(v) < s.min) || (s.max !== undefined && Number(v) > s.max)) bad(t("validation.between", { min: s.min ?? 0, max: s.max ?? "∞" }));
      }
    }
  });
  const form = useForm<Record<string, string>>({ resolver: zodResolver(schema), values: initial });
  const errs = form.formState.errors;
  const submit = form.handleSubmit((v) => {
    const patch: Record<string, number> = {};
    for (const s of specs) {
      let num: number;
      if (s.kind === "usd") num = parseUSD(v[s.key]!);
      else if (s.kind === "duration") {
        const seconds = Number(v[s.key]) * DURATION_FACTORS[(v[`${s.key}__unit`] ?? "s") as DurationUnit];
        num = Math.round(seconds / BASE_SECONDS[s.base]);
      } else num = Number(v[s.key]);
      if (num !== settings[s.key]) patch[s.key] = num;
    }
    if (Object.keys(patch).length) save.mutate(patch as Schemas["SettingsPatch"]);
  });
  return (
    <Section n={n} title={title}>
      <form onSubmit={submit} noValidate className="flex flex-col gap-4">
        <div className="grid gap-4 sm:grid-cols-2">
          {specs.map((s) => {
            const id = `set-${s.key}`;
            const err = errs[s.key]?.message as string | undefined;
            const current =
              s.kind === "usd" ? formatUSD(settings[s.key]) : s.kind === "duration" ? formatDuration(settings[s.key] * BASE_SECONDS[s.base]) : String(settings[s.key]);
            return (
              <Field key={s.key} label={t(`adminSettings.f.${s.key}`)} htmlFor={id} hint={t("adminSettings.current", { value: current })} error={err}>
                {s.kind === "duration" ? (
                  <div className="flex gap-2">
                    <Input id={id} inputMode="decimal" className="num" aria-invalid={!!err} {...form.register(s.key)} />
                    <NativeSelect aria-label={t("adminSettings.unit")} className="w-24" {...form.register(`${s.key}__unit`)}>
                      {UNITS.map((u) => (
                        <option key={u} value={u}>
                          {t(`adminSettings.units.${u}`)}
                        </option>
                      ))}
                    </NativeSelect>
                  </div>
                ) : (
                  <div className="relative">
                    {s.kind === "usd" ? <span className="num pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-muted">$</span> : null}
                    <Input id={id} inputMode="decimal" className={s.kind === "usd" ? "num pl-6" : "num"} aria-invalid={!!err} {...form.register(s.key)} />
                  </div>
                )}
              </Field>
            );
          })}
        </div>
        {note ? <p className="text-[12px] text-muted">{note}</p> : null}
        <div>
          <Button type="submit" variant="primary" disabled={save.isPending || !form.formState.isDirty}>
            {t("common.save")}
          </Button>
        </div>
      </form>
    </Section>
  );
}

const DEFAULT_TOKEN_MULTIPLIERS = {
  input: "1",
  cache_read: "0.05",
  cache_write_5m: "1.25",
  cache_write_1h: "2",
  output: "5",
} as const;

const TOKEN_MULT_KEYS = ["input", "cache_read", "cache_write_5m", "cache_write_1h", "output"] as const;

function Multipliers({ settings }: { settings: Settings }) {
  const { t } = useTranslation();
  const save = useSave();
  const models = useQuery(modelsQuery);
  const mult = z.string().refine((v) => /^\d+(\.\d+)?$/.test(v.trim()) && Number(v) >= 0 && Number(v) <= 100, t("validation.between", { min: 0, max: 100 }));
  const schema = z
    .object({
      plan: mult,
      standard: mult,
      force: mult,
      token_input: mult,
      token_cache_read: mult,
      token_cache_write_5m: mult,
      token_cache_write_1h: mult,
      token_output: mult,
      models: z.array(z.object({ model: z.string().trim().min(1, t("validation.required")), value: mult })),
    })
    .superRefine((v, ctx) => {
      const seen = new Set<string>();
      v.models.forEach((m, i) => {
        if (seen.has(m.model.trim())) ctx.addIssue({ code: "custom", path: ["models", i, "model"], message: t("validation.duplicate") });
        seen.add(m.model.trim());
      });
    });
  type Values = z.infer<typeof schema>;
  const initial: Values = useMemo(
    () => ({
      plan: String(settings.tier_multipliers.plan),
      standard: String(settings.tier_multipliers.standard),
      force: String(settings.tier_multipliers.force),
      token_input: String(settings.token_multipliers.input),
      token_cache_read: String(settings.token_multipliers.cache_read),
      token_cache_write_5m: String(settings.token_multipliers.cache_write_5m),
      token_cache_write_1h: String(settings.token_multipliers.cache_write_1h),
      token_output: String(settings.token_multipliers.output),
      models: Object.entries(settings.model_multipliers)
        .sort(([a], [b]) => a.localeCompare(b))
        .map(([model, value]) => ({ model, value: String(value) })),
    }),
    [settings],
  );
  const form = useForm<Values>({ resolver: zodResolver(schema), values: initial });
  const rows = useFieldArray({ control: form.control, name: "models" });
  const errs = form.formState.errors;
  const resetTokenMults = () => {
    for (const k of TOKEN_MULT_KEYS) {
      form.setValue(`token_${k}`, DEFAULT_TOKEN_MULTIPLIERS[k], { shouldDirty: true, shouldValidate: true });
    }
  };
  return (
    <Section n={1} title={t("adminSettings.multipliers")}>
      <form
        noValidate
        className="flex flex-col gap-5"
        onSubmit={form.handleSubmit((v) =>
          save.mutate({
            tier_multipliers: { plan: Number(v.plan), standard: Number(v.standard), force: Number(v.force) },
            token_multipliers: {
              input: Number(v.token_input),
              cache_read: Number(v.token_cache_read),
              cache_write_5m: Number(v.token_cache_write_5m),
              cache_write_1h: Number(v.token_cache_write_1h),
              output: Number(v.token_output),
            },
            model_multipliers: Object.fromEntries(v.models.map((m) => [m.model.trim(), Number(m.value)])),
          }),
        )}
      >
        <div className="grid gap-4 sm:grid-cols-3">
          {(["plan", "standard", "force"] as const).map((k) => (
            <Field key={k} label={t(`adminSettings.tierMult`, { tier: t(`tier.${k}`) })} htmlFor={`mult-${k}`} error={errs[k]?.message}>
              <Input id={`mult-${k}`} inputMode="decimal" className="num" aria-invalid={!!errs[k]} {...form.register(k)} />
            </Field>
          ))}
        </div>
        <div className="flex flex-col gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h3 className="label-mono">{t("adminSettings.tokenMult")}</h3>
            <Button type="button" size="sm" variant="ghost" onClick={resetTokenMults}>
              <RotateCcw aria-hidden />
              {t("adminSettings.resetDefaults")}
            </Button>
          </div>
          <div className="grid gap-4 sm:grid-cols-5">
            {TOKEN_MULT_KEYS.map((k) => {
              const fieldName = `token_${k}` as const;
              return (
                <Field key={k} label={t(`adminSettings.tokenMultFields.${k}`)} htmlFor={`mult-token-${k}`} error={errs[fieldName]?.message}>
                  <Input id={`mult-token-${k}`} inputMode="decimal" className="num" aria-invalid={!!errs[fieldName]} {...form.register(fieldName)} />
                </Field>
              );
            })}
          </div>
          <p className="text-[12px] text-muted">{t("adminSettings.tokenMultHint")}</p>
        </div>
        <div>
          <h3 className="label-mono mb-2" id="model-mult-label">
            {t("adminSettings.modelMult")}
          </h3>
          <table className="w-full text-[13px]" aria-labelledby="model-mult-label">
            <thead>
              <tr className="border-t-2 border-b border-ink">
                <th scope="col" className="label-mono px-2 py-2 text-left">
                  {t("usage.model")}
                </th>
                <th scope="col" className="label-mono w-32 px-2 py-2 text-left">
                  {t("adminSettings.multiplier")}
                </th>
                <th scope="col" className="w-12">
                  <span className="sr-only">{t("common.actions")}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {rows.fields.length === 0 ? (
                <tr className="border-b border-rule">
                  <td colSpan={3} className="px-2 py-3 text-muted">
                    {t("adminSettings.noModelMult")}
                  </td>
                </tr>
              ) : null}
              {rows.fields.map((f, i) => (
                <tr key={f.id} className="border-b border-rule align-top">
                  <td className="px-2 py-2">
                    <Input
                      aria-label={t("adminSettings.modelName", { n: i + 1 })}
                      list="settings-models"
                      className="num h-9"
                      aria-invalid={!!errs.models?.[i]?.model}
                      {...form.register(`models.${i}.model`)}
                    />
                    {errs.models?.[i]?.model ? <p className="mt-1 text-[12px] font-semibold">{errs.models[i]!.model!.message}</p> : null}
                  </td>
                  <td className="px-2 py-2">
                    <Input aria-label={t("adminSettings.multiplierFor", { n: i + 1 })} inputMode="decimal" className="num h-9" aria-invalid={!!errs.models?.[i]?.value} {...form.register(`models.${i}.value`)} />
                    {errs.models?.[i]?.value ? <p className="mt-1 text-[12px] font-semibold">{errs.models[i]!.value!.message}</p> : null}
                  </td>
                  <td className="px-2 py-2">
                    <Button variant="ghost" size="icon-sm" aria-label={t("adminSettings.removeRow", { n: i + 1 })} onClick={() => rows.remove(i)}>
                      <Trash2 aria-hidden />
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          <datalist id="settings-models">
            {models.data?.items.map((m) => (
              <option key={m} value={m} />
            ))}
          </datalist>
          <Button size="sm" className="mt-3" onClick={() => rows.append({ model: "", value: "1" })}>
            <Plus aria-hidden />
            {t("adminSettings.addRow")}
          </Button>
        </div>
        <div>
          <Button type="submit" variant="primary" disabled={save.isPending || !form.formState.isDirty}>
            {t("common.save")}
          </Button>
        </div>
      </form>
    </Section>
  );
}

function PricesAndReconcile({ settings }: { settings: Settings }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const prices = useQuery(pricesQuery);
  const overview = useQuery(overviewQuery);
  const save = useSave();
  const form = useForm<{ url: string }>({
    resolver: zodResolver(z.object({ url: z.string().trim().url(t("validation.url")) })),
    values: { url: settings.price_url },
  });
  const refresh = useApiMutation({
    mutationFn: () => unwrap(api.POST("/admin/prices/refresh")),
    success: t("adminSettings.pricesRefreshed"),
    onSuccess: (p) => qc.setQueryData(keys.prices, p),
  });
  const reconcile = useApiMutation({
    mutationFn: () => unwrap(api.POST("/admin/reconcile")),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.overview }),
    success: t("adminOverview.reconcileDone"),
  });
  const p = prices.data;
  const r = overview.data?.last_reconcile;
  return (
    <div className="grid gap-6 xl:grid-cols-2">
      <Section
        n={8}
        title={t("adminSettings.prices")}
        aside={
          <Button size="sm" onClick={() => refresh.mutate()} disabled={refresh.isPending}>
            <RefreshCw aria-hidden />
            {t("adminSettings.refreshNow")}
          </Button>
        }
      >
        {prices.error ? <ErrorBox error={prices.error} onRetry={() => prices.refetch()} /> : null}
        <dl className="mb-4 divide-y divide-rule border-y-2 border-ink text-[13px]">
          {(
            [
              [t("adminSettings.priceOrigin"), p ? t(`adminSettings.origin.${p.origin}`) : "—"],
              [t("adminSettings.priceModels"), p ? String(p.models) : "—"],
              [t("adminSettings.priceFetched"), formatDateTime(p?.fetched_at)],
              [t("adminSettings.priceAttempt"), formatDateTime(p?.last_attempt_at)],
              [t("adminSettings.priceError"), p?.last_error || "—"],
            ] as const
          ).map(([k, v]) => (
            <div key={k} className="grid grid-cols-[130px_1fr] gap-3 py-2">
              <dt className="label-mono self-center text-muted">{k}</dt>
              <dd className="num break-all">{v}</dd>
            </div>
          ))}
        </dl>
        <form noValidate className="flex flex-col gap-3" onSubmit={form.handleSubmit((v) => v.url !== settings.price_url && save.mutate({ price_url: v.url }))}>
          <Field label={t("adminSettings.f.price_url")} htmlFor="price-url" error={form.formState.errors.url?.message}>
            <Input id="price-url" className="num" aria-invalid={!!form.formState.errors.url} {...form.register("url")} />
          </Field>
          <div>
            <Button type="submit" variant="primary" disabled={save.isPending || !form.formState.isDirty}>
              {t("common.save")}
            </Button>
          </div>
        </form>
      </Section>
      <Section
        n={9}
        title={t("adminOverview.reconcile")}
        aside={
          <Button size="sm" onClick={() => reconcile.mutate()} disabled={reconcile.isPending}>
            <Scale aria-hidden />
            {t("adminOverview.reconcileNow")}
          </Button>
        }
      >
        {overview.isPending ? (
          <Skeleton className="h-20" />
        ) : r ? (
          <dl className="divide-y divide-rule border-y-2 border-ink text-[13px]">
            {(
              [
                [t("adminSettings.reconcileResult"), <span className={r.ok ? "label-mono bg-ink px-1.5 py-0.5 text-bg" : "label-mono bg-red px-1.5 py-0.5 text-on-red"}>{r.ok ? t("adminOverview.reconcileOk") : t("adminOverview.reconcileBad")}</span>],
                [t("adminSettings.reconcileAt"), formatDateTime(r.finished_at)],
                [t("adminSettings.balanceMismatches"), String(r.balance_mismatches)],
                [t("adminSettings.chargeDiff"), formatUSD(r.charge_diff_micro)],
              ] as const
            ).map(([k, v]) => (
              <div key={k} className="grid grid-cols-[130px_1fr] gap-3 py-2">
                <dt className="label-mono self-center text-muted">{k}</dt>
                <dd className="num">{v}</dd>
              </div>
            ))}
          </dl>
        ) : (
          <p className="text-[13px] text-muted">{t("adminOverview.neverReconciled")}</p>
        )}
      </Section>
    </div>
  );
}

function AdminSettings() {
  const { t } = useTranslation();
  const q = useQuery(settingsQuery);
  if (q.error) return <ErrorBox error={q.error} onRetry={() => q.refetch()} />;
  const s = q.data;
  return (
    <>
      <PageHeader code="OB-16" title={t("adminSettings.title")} />
      {!s ? (
        <Skeleton className="h-96" />
      ) : (
        <div className="flex flex-col gap-6">
          <Multipliers settings={s} />
          <div className="grid gap-6 xl:grid-cols-2">
            <NumberGroup
              n={2}
              title={t("adminSettings.routing")}
              settings={s}
              specs={[
                { key: "watermark_5h_percent", kind: "float", min: 0, max: 100 },
                { key: "watermark_penalty", kind: "float", min: 0, max: 1 },
                { key: "standard_min_headroom_micro", kind: "usd" },
                { key: "sticky_ttl_seconds", kind: "duration", base: "s" },
                { key: "sticky_ttl_1h_seconds", kind: "duration", base: "s" },
              ]}
            />
            <NumberGroup
              n={3}
              title={t("adminSettings.holds")}
              settings={s}
              specs={[
                { key: "hold_cap_micro", kind: "usd" },
                { key: "hold_default_max_tokens", kind: "int", min: 1 },
                { key: "max_retries", kind: "int", min: 0, max: 10 },
                { key: "default_user_concurrency", kind: "int", min: 0 },
              ]}
            />
          </div>
          <NumberGroup
            n={4}
            title={t("adminSettings.sync")}
            settings={s}
            note={t("adminSettings.syncNote")}
            specs={[
              { key: "quota_refresh_seconds", kind: "duration", base: "s" },
              { key: "credential_poll_seconds", kind: "duration", base: "s" },
              { key: "probe_interval_seconds", kind: "duration", base: "s" },
              { key: "stale_after_seconds", kind: "duration", base: "s" },
              { key: "models_poll_minutes", kind: "duration", base: "min" },
              { key: "price_refresh_hours", kind: "duration", base: "h" },
              { key: "upstream_idle_timeout_seconds", kind: "duration", base: "s" },
              { key: "auto_renew_lead_hours", kind: "duration", base: "h" },
              { key: "cooldown_5xx_seconds", kind: "duration", base: "s" },
              { key: "cooldown_429_default_seconds", kind: "duration", base: "s" },
            ]}
          />
          <div className="grid gap-6 xl:grid-cols-2">
            <Exposure settings={s} />
            <Estimator settings={s} />
          </div>
          <NumberGroup
            n={7}
            title={t("adminSettings.publicRates")}
            settings={s}
            note={t("adminSettings.publicRatesNote")}
            specs={[
              { key: "public_query_ip_per_minute", kind: "int", min: 1, max: 10000 },
              { key: "public_query_key_per_minute", kind: "int", min: 1, max: 10000 },
              { key: "status_key_per_minute", kind: "int", min: 1, max: 10000 },
              { key: "admin_token_per_minute", kind: "int", min: 1, max: 10000 },
            ]}
          />
          <PricesAndReconcile settings={s} />
          <Notifications settings={s} />
          <div className="grid gap-6 xl:grid-cols-2">
            <NumberGroup
              n={11}
              title={t("adminSettings.safeguard")}
              settings={s}
              note={t("adminSettings.safeguardNote")}
              specs={[
                { key: "safeguard_default_allowance", kind: "int", min: 1, max: 1000 },
                { key: "safeguard_default_reset_cards", kind: "int", min: 0, max: 1000 },
                { key: "safeguard_hash_min_chars", kind: "int", min: 0, max: 10000 },
              ]}
            />
            <RelayErrors settings={s} />
          </div>
          <AdminTokens n={13} />
        </div>
      )}
    </>
  );
}

/** Push notification settings: the backlog threshold and the VAPID contact. */
function Notifications({ settings }: { settings: Settings }) {
  const { t } = useTranslation();
  const save = useSave();
  const schema = z.object({
    backlog: z.string().refine((v) => /^\d+$/.test(v.trim()) && Number(v) >= 1, t("validation.between", { min: 1, max: "∞" })),
    subject: z
      .string()
      .trim()
      .refine((v) => v === "" || v.startsWith("mailto:") || v.startsWith("https://"), t("adminSettings.vapidInvalid")),
  });
  type V = z.infer<typeof schema>;
  const form = useForm<V>({
    resolver: zodResolver(schema),
    values: { backlog: String(settings.stream_backlog_threshold), subject: settings.vapid_subject },
  });
  const errs = form.formState.errors;
  return (
    <Section n={10} title={t("adminSettings.notifications")}>
      <form
        noValidate
        className="flex flex-col gap-4"
        onSubmit={form.handleSubmit((v) => {
          const patch: Schemas["SettingsPatch"] = {};
          if (Number(v.backlog) !== settings.stream_backlog_threshold) patch.stream_backlog_threshold = Number(v.backlog);
          if (v.subject.trim() !== settings.vapid_subject) patch.vapid_subject = v.subject.trim();
          if (Object.keys(patch).length) save.mutate(patch);
        })}
      >
        <div className="grid gap-4 sm:grid-cols-2">
          <Field
            label={t("adminSettings.f.stream_backlog_threshold")}
            htmlFor="set-backlog"
            hint={t("adminSettings.current", { value: String(settings.stream_backlog_threshold) })}
            error={errs.backlog?.message}
          >
            <Input id="set-backlog" inputMode="numeric" className="num" aria-invalid={!!errs.backlog} {...form.register("backlog")} />
          </Field>
          <Field
            label={t("adminSettings.f.vapid_subject")}
            htmlFor="set-vapid"
            hint={t("adminSettings.vapidEffective", { value: settings.vapid_subject_effective })}
            error={errs.subject?.message}
          >
            <Input id="set-vapid" className="num" placeholder="mailto:ops@example.com" aria-invalid={!!errs.subject} {...form.register("subject")} />
          </Field>
        </div>
        <p className="text-[12px] text-muted">{t("adminSettings.notificationsNote")}</p>
        <div>
          <Button type="submit" variant="primary" disabled={save.isPending || !form.formState.isDirty}>
            {t("common.save")}
          </Button>
        </div>
      </form>
    </Section>
  );
}

/** Language of error.message in relay (/v1) answers. */
function RelayErrors({ settings }: { settings: Settings }) {
  const { t } = useTranslation();
  const save = useSave();
  return (
    <Section n={12} title={t("adminSettings.relayErrors")}>
      <div className="flex flex-col gap-4">
        <Field label={t("adminSettings.f.relay_error_locale")} htmlFor="set-relay-locale" hint={t("adminSettings.relayErrorsHint")}>
          <NativeSelect
            id="set-relay-locale"
            value={settings.relay_error_locale}
            disabled={save.isPending}
            onChange={(e) => save.mutate({ relay_error_locale: e.target.value as Settings["relay_error_locale"] })}
          >
            <option value="zh-CN">简体中文</option>
            <option value="en">English</option>
          </NativeSelect>
        </Field>
        <p className="text-[12px] text-muted">{t("adminSettings.relayErrorsNote")}</p>
      </div>
    </Section>
  );
}

/** Global exposed models and the probe model (accounts may override both). */
function Exposure({ settings }: { settings: Settings }) {
  const { t } = useTranslation();
  const save = useSave();
  const accounts = useQuery(accountsQuery);
  const served = [...new Set((accounts.data?.items ?? []).flatMap((a) => a.runtime.models))].sort();
  const schema = z.object({ exposed: z.string(), probe: z.string().trim().min(1, t("validation.required")) });
  type V = z.infer<typeof schema>;
  const form = useForm<V>({
    resolver: zodResolver(schema),
    values: { exposed: settings.exposed_models.join("\n"), probe: settings.probe_model },
  });
  const errs = form.formState.errors;
  return (
    <Section n={5} title={t("adminSettings.exposure")}>
      <form
        noValidate
        className="flex flex-col gap-4"
        onSubmit={form.handleSubmit((v) => {
          const exposed = [...new Set(v.exposed.split(/[\n,]/).map((x) => x.trim()).filter(Boolean))];
          const patch: Schemas["SettingsPatch"] = {};
          if (exposed.join("\n") !== settings.exposed_models.join("\n")) patch.exposed_models = exposed;
          if (v.probe !== settings.probe_model) patch.probe_model = v.probe;
          if (Object.keys(patch).length) save.mutate(patch);
        })}
      >
        <Field label={t("adminSettings.f.exposed_models")} htmlFor="set-exposed" hint={t("adminSettings.servedNow", { v: served.join(", ") || "—" })}>
          <Textarea id="set-exposed" rows={4} className="num" {...form.register("exposed")} />
        </Field>
        <Field label={t("adminSettings.f.probe_model")} htmlFor="set-probe" error={errs.probe?.message}>
          <Input id="set-probe" className="num" aria-invalid={!!errs.probe} {...form.register("probe")} />
        </Field>
        <p className="text-[12px] text-muted">{t("adminSettings.exposureNote")}</p>
        <div>
          <Button type="submit" variant="primary" disabled={save.isPending || !form.formState.isDirty}>
            {t("common.save")}
          </Button>
        </div>
      </form>
    </Section>
  );
}

/** The quota estimator: its settings as JSON, rebuild, model weights and calibrations. */
function Estimator({ settings }: { settings: Settings }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const save = useSave();
  const accounts = useQuery(accountsQuery);
  const weights = useQuery(quotaWeightsQuery);
  const cals = useQuery(quotaCalibrationsQuery);
  const initial = useMemo(() => JSON.stringify(settings.quota_estimator, null, 2), [settings.quota_estimator]);
  const schema = z.object({
    json: z.string().refine((v) => {
      try {
        const o = JSON.parse(v) as unknown;
        return !!o && typeof o === "object" && !Array.isArray(o);
      } catch {
        return false;
      }
    }, t("adminSettings.invalidJson")),
  });
  type V = z.infer<typeof schema>;
  const form = useForm<V>({ resolver: zodResolver(schema), values: { json: initial } });
  const errs = form.formState.errors;
  const rebuild = useApiMutation({
    mutationFn: () => unwrap(api.POST("/admin/quota/rebuild")),
    success: t("adminSettings.rebuilt"),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.accounts }),
  });
  const [item, setItem] = useState("");
  const [account, setAccount] = useState("");
  const start = useApiMutation({
    mutationFn: () => unwrap(api.POST("/admin/quota/calibrations", { body: { item_id: item, account_id: account } })),
    success: t("adminSettings.calStarted"),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.quotaCalibrations }),
  });
  const stop = useApiMutation({
    mutationFn: (id: number) => unwrap(api.POST("/admin/quota/calibrations/{calibrationId}/stop", { params: { path: { calibrationId: id } } })),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.quotaCalibrations }),
  });
  const remove = useApiMutation({
    mutationFn: (id: number) => unwrap(api.DELETE("/admin/quota/calibrations/{calibrationId}", { params: { path: { calibrationId: id } } })),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.quotaCalibrations }),
  });
  const items = ((settings.quota_estimator.weights as { items?: { id: string; name?: string }[] }).items ?? []).filter((x) => x.id);
  type Cal = { id: number; item?: { id?: string; name?: string }; auth_index?: string; started_at?: string; ended_at?: string; final?: boolean };
  const calRows = (cals.data?.items ?? []) as unknown as Cal[];
  const accountName = (id?: string) => (accounts.data?.items ?? []).find((a) => a.id === id)?.name ?? id ?? "—";
  return (
    <Section
      n={6}
      title={t("adminSettings.estimator")}
      aside={
        <Button size="sm" onClick={() => rebuild.mutate()} disabled={rebuild.isPending} title={t("adminSettings.rebuildHint")}>
          <RotateCcw aria-hidden />
          {t("adminSettings.rebuild")}
        </Button>
      }
    >
      <form
        noValidate
        className="flex flex-col gap-4"
        onSubmit={form.handleSubmit((v) => save.mutate({ quota_estimator: JSON.parse(v.json) as Schemas["QuotaEstimatorSettings"] }))}
      >
        <Field label="quota_estimator" htmlFor="set-qe" hint={t("adminSettings.estimatorNote")} error={errs.json?.message}>
          <Textarea id="set-qe" rows={12} className="num text-[12px]" aria-invalid={!!errs.json} {...form.register("json")} />
        </Field>
        <div>
          <Button type="submit" variant="primary" disabled={save.isPending || !form.formState.isDirty}>
            {t("common.save")}
          </Button>
        </div>
      </form>
      <details className="mt-4 border border-ink">
        <summary className="cursor-pointer px-3 py-2 text-[13px] font-semibold">{t("adminSettings.weights")}</summary>
        <pre className="num max-h-72 overflow-auto border-t border-ink p-3 text-[12px]">
          {weights.data?.stored ? JSON.stringify(weights.data.weights, null, 2) : t("adminSettings.weightsNone")}
        </pre>
      </details>
      <div className="mt-4 border border-ink">
        <h3 className="label-mono border-b border-ink px-3 py-2">{t("adminSettings.calibrations")}</h3>
        <div className="flex flex-wrap items-end gap-2 border-b border-rule p-3">
          <Field label={t("adminSettings.calItem")} htmlFor="cal-item">
            <NativeSelect id="cal-item" value={item} onChange={(e) => setItem(e.target.value)}>
              <option value="">—</option>
              {items.map((x) => (
                <option key={x.id} value={x.id}>
                  {x.name || x.id}
                </option>
              ))}
            </NativeSelect>
          </Field>
          <Field label={t("adminSettings.calAccount")} htmlFor="cal-acc">
            <NativeSelect id="cal-acc" value={account} onChange={(e) => setAccount(e.target.value)}>
              <option value="">—</option>
              {(accounts.data?.items ?? []).map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name}
                </option>
              ))}
            </NativeSelect>
          </Field>
          <Button size="sm" variant="primary" disabled={!item || !account || start.isPending} onClick={() => start.mutate()}>
            {t("adminSettings.startCal")}
          </Button>
        </div>
        {calRows.length === 0 ? (
          <p className="px-3 py-3 text-[13px] text-muted">{t("adminSettings.noCalibrations")}</p>
        ) : (
          <ul className="divide-y divide-rule text-[12px]">
            {calRows.map((c) => {
              const running = !c.ended_at;
              return (
                <li key={c.id} className="num flex flex-wrap items-center gap-2 px-3 py-1.5">
                  <span className="min-w-0 flex-1 truncate">
                    {c.item?.name || c.item?.id || "—"} · {accountName(c.auth_index)} · {formatDateTime(c.started_at)}
                    {running ? "" : ` → ${formatDateTime(c.ended_at)}`}
                  </span>
                  {running ? (
                    <Button size="sm" onClick={() => stop.mutate(c.id)} aria-label={t("adminSettings.calStop")}>
                      <Square aria-hidden />
                    </Button>
                  ) : null}
                  <Button size="sm" variant="danger" onClick={() => remove.mutate(c.id)} aria-label={t("common.delete")}>
                    <Trash2 aria-hidden />
                  </Button>
                </li>
              );
            })}
          </ul>
        )}
      </div>
    </Section>
  );
}
