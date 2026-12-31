'use client';

import { useCallback, useEffect, useState } from 'react';
import { History } from 'lucide-react';
import { api } from '@/lib/api';
import type { RemovedNode } from '@/types';
import { formatDuration } from '@/components/nodes/NodeOutages';
import { Button } from '@/components/ui/Button';
import { useAuth } from '@/components/providers/AuthProvider';
import { useNotice } from '@/components/providers/NoticeProvider';

const declined = (r: RemovedNode) => `asdl:another-machine:${r.id}:${r.node_id}`;

// Offers a node that was removed and added again its history back. It asks, because another machine can have the
// same name. With nodeId only for that node, else for all of them.
export function SameMachine({ nodeId, onRestored }: { nodeId?: string; onRestored?: () => void }) {
  const { user } = useAuth();
  const isAdmin = user?.role === 'admin';
  const showNotice = useNotice();
  const [offers, setOffers] = useState<RemovedNode[]>([]);
  const [busy, setBusy] = useState('');
  const [error, setError] = useState('');

  const load = useCallback(() => {
    if (!isAdmin) return;
    api
      .getRemovedNodes()
      .then(list => setOffers(list.filter(r => r.node_id && (!nodeId || r.node_id === nodeId) && !localStorage.getItem(declined(r)))))
      .catch(() => {});
  }, [isAdmin, nodeId]);

  useEffect(() => {
    load();
    const timer = setInterval(load, 15000); // a node can be added while the page is open
    return () => clearInterval(timer);
  }, [load]);

  const restore = async (r: RemovedNode) => {
    setBusy(r.id);
    setError('');
    try {
      await api.restoreNodeHistory(r.node_id!, r.id);
      setOffers(list => list.filter(x => x.id !== r.id));
      showNotice('ok', `${r.hostname} has its history back.`);
      onRestored?.();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not restore the history');
    } finally {
      setBusy('');
    }
  };

  return offers.map(r => (
    <div key={r.id} className="rounded-lg border border-border bg-surface px-4 py-3 flex flex-col sm:flex-row sm:items-center justify-between gap-3">
      <div className="flex items-start gap-3 min-w-0 flex-1">
        <History className="h-4 w-4 mt-0.5 flex-shrink-0 text-text-secondary" />
        <div className="text-sm">
          <p className="text-text-primary">Is this the same {r.hostname} you removed {formatDuration((Date.now() - Date.parse(r.removed_at)) / 1000)} ago?</p>
          <p className="text-xs text-text-secondary mt-0.5">
            It can have its history back: {r.jobs} job{r.jobs !== 1 && 's'}, {r.outages} outage{r.outages !== 1 && 's'}, its graphs, and its place in the
            Hub&apos;s backups if it had one.
          </p>
          {error && <p role="alert" className="text-xs text-status-red mt-1">{error}</p>}
        </div>
      </div>
      <div className="flex justify-end gap-2">
        <Button
          variant="ghost"
          disabled={!!busy}
          onClick={() => {
            localStorage.setItem(declined(r), '1');
            setOffers(list => list.filter(x => x.id !== r.id));
          }}
        >
          No, another machine
        </Button>
        <Button variant="primary" loading={busy === r.id} onClick={() => restore(r)}>Restore its history</Button>
      </div>
    </div>
  ));
}
