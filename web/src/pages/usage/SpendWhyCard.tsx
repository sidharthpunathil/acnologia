import { useEffect, useMemo, useRef, useState } from "react";
import { RiQuestionLine } from "@remixicon/react";
import { Select, SelectItem } from "@/components/base/select/select";
import { Spinner } from "@/components/base/spinner/spinner";
import { Callout, EmptyState, Section } from "@/components/acn";
import { cx } from "@/utils/cx";
import { errorMessage } from "../../lib/api";
import { num } from "../../lib/format";
import { fetchSpendExplanation, usd, type SpendExplanation, type SpendReason, type UsageReport } from "../../lib/usage";
import { dayLabel } from "./SpendChartCard";

const WHOLE = "range";

/** Where the money went: every app, service and endpoint, and every Claude
 * feature, that cost money in the range or on one day, largest first. */
export function SpendWhyCard({ data }: { data: UsageReport }) {
  const days = useMemo(() => {
    const spend = new Map<string, number>();
    for (const d of data.provider.by_day) spend.set(d.key, (spend.get(d.key) ?? 0) + d.cost_usd);
    for (const d of data.ai.by_day) spend.set(d.key, (spend.get(d.key) ?? 0) + d.cost_usd);
    return [...spend.entries()].filter(([, v]) => v > 0).sort(([a], [b]) => (a < b ? 1 : -1));
  }, [data]);
  const [pick, setPick] = useState<string>(WHOLE);
  const [ex, setEx] = useState<SpendExplanation | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const seq = useRef(0);

  useEffect(() => {
    if (pick !== WHOLE && !days.some(([d]) => d === pick)) setPick(WHOLE);
  }, [days, pick]);

  useEffect(() => {
    const mine = ++seq.current;
    setLoading(true);
    setError(null);
    fetchSpendExplanation(pick === WHOLE ? { days: data.days } : { day: pick })
      .then((r) => mine === seq.current && setEx(r))
      .catch((e) => mine === seq.current && setError(errorMessage(e)))
      .finally(() => mine === seq.current && setLoading(false));
  }, [pick, data.days, data.since, data.until]);

  const reasons = ex ? ex.reasons.filter((r) => r.cost_usd > 0) : [];
  const free = ex ? ex.reasons.length - reasons.length : 0;

  return (
    <Section
      title="Where the money went"
      description="Each line is one app calling one endpoint of a service, or one Claude feature and what it ran for. Ids in paths are folded into {id}."
      actions={
        <div className="flex items-center gap-2">
          {loading && <Spinner size="xs" aria-label="Loading spend reasons" />}
          <Select
            aria-label="Explain spend for"
            selectedKey={pick}
            onSelectionChange={(k) => k != null && setPick(String(k))}
            className="w-56"
            popoverClassName="w-(--trigger-width)"
          >
            {[
              <SelectItem key={WHOLE} id={WHOLE} textValue="Whole range">
                Whole range
              </SelectItem>,
              ...days.map(([d, v]) => (
                <SelectItem key={d} id={d} textValue={dayLabel(d)}>
                  <span className="flex w-full justify-between gap-3">
                    <span>{dayLabel(d)}</span>
                    <span className="font-mono text-text-tertiary tabular-nums">{usd(v)}</span>
                  </span>
                </SelectItem>
              )),
            ]}
          </Select>
        </div>
      }
    >
      {error ? (
        <Callout tone="warning">Spend reasons could not load: {error}</Callout>
      ) : !ex ? null : reasons.length === 0 ? (
        <EmptyState
          compact
          icon={RiQuestionLine}
          title="Nothing cost money here"
          body={
            ex.requests > 0
              ? `${num(ex.requests)} provider requests ran, none priced. Add offer prices or a cost per request to see what they cost.`
              : "No priced provider requests or Claude calls in this range."
          }
        />
      ) : (
        <div className={cx("flex flex-col gap-4 transition-opacity duration-150", loading && "opacity-60")}>
          <ol className="flex flex-col divide-y divide-border-secondary overflow-hidden rounded-2xl border border-border-table">
            {reasons.map((r, i) => (
              <ReasonRow key={i} r={r} />
            ))}
            {ex.other && ex.other.cost_usd > 0 && <ReasonRow r={ex.other} />}
          </ol>
          {(free > 0 || ex.unpriced_requests > 0) && (
            <p className="text-caption-1-regular text-text-tertiary">
              {ex.unpriced_requests > 0 && `${num(ex.unpriced_requests)} requests had no price and are not counted above. `}
              {free > 0 && `${num(free)} more reasons cost nothing.`}
            </p>
          )}
        </div>
      )}
    </Section>
  );
}

function ReasonRow({ r }: { r: SpendReason }) {
  const detail: string[] = [];
  if (r.kind === "provider") {
    if (r.keys && r.keys.length > 0) detail.push(r.keys.length === 1 ? `key ${r.keys[0].label}` : `keys ${r.keys.map((k) => k.label).join(", ")}`);
  }
  if (r.kind === "ai" && r.model) detail.push(r.model);
  detail.push(r.first_at.slice(0, 10) === r.last_at.slice(0, 10) ? dayLabel(r.first_at.slice(0, 10)) : `${dayLabel(r.first_at.slice(0, 10))} to ${dayLabel(r.last_at.slice(0, 10))}`);
  return (
    <li className="flex items-start gap-4 px-4 py-3">
      <div className="min-w-0 flex-1">
        <p className="text-body-2-regular text-text-primary [overflow-wrap:anywhere]">{r.why}</p>
        <p className="mt-0.5 truncate text-caption-1-regular text-text-tertiary">{detail.join(" · ")}</p>
        <div className="mt-1.5 h-1 w-full max-w-[160px] overflow-hidden rounded-full bg-chart-track" aria-hidden="true">
          <div
            className={cx("h-full rounded-full", r.kind === "ai" ? "bg-chart-1" : "bg-chart-2")}
            style={{ width: `${Math.max(r.cost_usd > 0 ? 2 : 0, r.share * 100)}%` }}
          />
        </div>
      </div>
      <div className="shrink-0 text-end">
        <span className="block font-mono text-text-primary tabular-nums">{usd(r.cost_usd)}</span>
        <span className="block font-mono text-caption-1-regular text-text-tertiary tabular-nums">{Math.round(r.share * 1000) / 10}%</span>
      </div>
    </li>
  );
}
