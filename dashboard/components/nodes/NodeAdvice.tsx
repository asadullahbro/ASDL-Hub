'use client';

import { useEffect, useState } from 'react';
import { Lightbulb, Server } from 'lucide-react';
import { api } from '@/lib/api';
import type { AdviceItem, AdviceReport, NodeResources } from '@/types';
import { Card } from '@/components/ui/Card';
import { Badge, type Tone } from '@/components/ui/Badge';

const TONE: Record<AdviceItem['severity'], Tone> = { critical: 'danger', warn: 'warning', info: 'info' };

const gb = (b: number) => (b / 1024 ** 3).toFixed(1);

// The advice report, refreshed every 30 s; null while loading or on a Hub too old to have it.
export function useAdvice(): AdviceReport | null {
  const [r, setR] = useState<AdviceReport | null>(null);
  useEffect(() => {
    const load = () => api.getAdvice().then(setR).catch(() => {});
    load();
    const t = setInterval(load, 30_000);
    return () => clearInterval(t);
  }, []);
  return r;
}

export function AdviceList({ items }: { items: AdviceItem[] }) {
  if (items.length === 0) return <p className="text-sm text-text-secondary">Nothing to do: resources look fine.</p>;
  return (
    <ul className="divide-y divide-border">
      {items.map(a => (
        <li key={a.code} className="py-2.5 first:pt-0 last:pb-0 text-sm">
          <div className="flex items-center gap-2">
            <Badge tone={TONE[a.severity]}>{a.severity}</Badge>
            <span className="text-text-primary font-medium">{a.title}</span>
          </div>
          {a.detail && <p className="mt-1 text-text-secondary">{a.detail}</p>}
          {a.action && <p className="mt-0.5 text-text-muted">→ {a.action}</p>}
        </li>
      ))}
    </ul>
  );
}

// Swap, stalls and the biggest programs, when the agent reports them.
export function ResourceFacts({ r }: { r?: NodeResources }) {
  if (!r) return <p className="text-xs text-text-muted">This node's agent does not report swap and pressure yet (update the agent).</p>;
  return (
    <div className="space-y-3 text-sm">
      <dl className="grid grid-cols-2 md:grid-cols-3 gap-4">
        <div>
          <dt className="text-xs text-text-secondary mb-0.5">Swap</dt>
          <dd className="text-text-primary">{r.swap_total ? `${gb(r.swap_used)} / ${gb(r.swap_total)} GB` : 'none'}</dd>
        </div>
        <div>
          <dt className="text-xs text-text-secondary mb-0.5">Waiting for disk</dt>
          <dd className="text-text-primary">{r.io_pressure < 0 ? '—' : `${r.io_pressure.toFixed(0)}%`}</dd>
        </div>
        <div>
          <dt className="text-xs text-text-secondary mb-0.5">Waiting for memory</dt>
          <dd className="text-text-primary">{r.mem_pressure < 0 ? '—' : `${r.mem_pressure.toFixed(0)}%`}</dd>
        </div>
      </dl>
      {r.top_procs?.length > 0 && (
        <div>
          <div className="text-xs text-text-secondary mb-1">Biggest programs</div>
          <div className="divide-y divide-border border-t border-border">
            {r.top_procs.map(p => (
              <div key={p.name} className="flex justify-between py-1.5">
                <span className="text-text-primary">
                  {p.name} <span className="text-text-muted">×{p.count}</span>
                </span>
                <span className="font-mono text-text-secondary">
                  {gb(p.rss)} GB{p.swap > 0 && <span className="text-text-muted"> (+{gb(p.swap)} swapped)</span>}
                </span>
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}

// Advice for one node, on its page. Hidden on a Hub too old to have it.
export function NodeAdvice({ nodeId }: { nodeId: string }) {
  const r = useAdvice();
  const m = r?.nodes.find(n => n.node_id === nodeId);
  if (!m) return null;
  return (
    <Card icon={Lightbulb} title="Resources and advice" description="What the machine is short of, and what to do about it.">
      <div className="space-y-5">
        <AdviceList items={m.advice} />
        <ResourceFacts r={m.resources} />
      </div>
    </Card>
  );
}

// The server the Hub itself runs on. It is not a node and runs nobody's apps, but when it is short of memory or
// disk everything stops, so it is shown (on the Nodes page) like one.
export function HubServerCard() {
  const r = useAdvice();
  if (!r) return null;
  const s = r.hub.stats;
  const memPct = s.memory_total ? Math.round((s.memory_used / s.memory_total) * 100) : 0;
  const diskPct = s.disk_total ? Math.round((s.disk_used / s.disk_total) * 100) : 0;
  return (
    <Card
      icon={Server}
      title="Hub server"
      description={`${s.hostname}: ${s.cpu_cores} cores, ${gb(s.memory_total)} GB RAM. Memory ${memPct}%, disk ${diskPct}%, load ${s.load_1.toFixed(1)}.`}
    >
      <div className="space-y-5">
        <AdviceList items={r.hub.advice} />
        <ResourceFacts r={s.resources} />
      </div>
    </Card>
  );
}
