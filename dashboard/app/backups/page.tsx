'use client';

import { useCallback, useEffect, useState } from 'react';
import { formatDistanceToNow } from 'date-fns';
import { Copy, DatabaseBackup, Download, KeyRound, Server } from 'lucide-react';
import { useAuth } from '@/components/providers/AuthProvider';
import { Badge } from '@/components/ui/Badge';
import { Button } from '@/components/ui/Button';
import { Card, EmptyState } from '@/components/ui/Card';
import { Field, Modal, inputClass, tdClass, thClass } from '@/components/ui/Modal';
import { PageHeader } from '@/components/ui/PageHeader';
import { HubBackupState, hubBackupApi } from '@/lib/hubBackups';

const size = (n: number) => (n >= 1 << 20 ? `${(n / (1 << 20)).toFixed(1)} MB` : `${Math.ceil(n / (1 << 10))} KB`);
const failed = (err: unknown) => (err instanceof Error ? err.message : 'Something went wrong');
const COPY = { sending: ['neutral', 'sending'], stored: ['success', 'stored'], failed: ['danger', 'failed'] } as const;

export default function BackupsPage() {
  const { user } = useAuth();
  const isAdmin = user?.role === 'admin';
  const [state, setState] = useState<HubBackupState | null>(null);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false);
  const [nodes, setNodes] = useState<string[] | null>(null); // being chosen
  const [key, setKey] = useState<{ recovery_key: string; key_id: string } | null>(null);
  const [asking, setAsking] = useState(false); // about replacing the key
  const [tail, setTail] = useState('');
  const [copied, setCopied] = useState(false);

  const load = useCallback(() => hubBackupApi.get().then(setState).catch(err => setError(failed(err))), []);

  const active = !!state && (state.running || !!state.backups[0]?.copies?.some(c => c.status === 'sending'));
  useEffect(() => {
    if (!isAdmin) return;
    load();
    const t = setInterval(load, active ? 3000 : 30000);
    return () => clearInterval(t);
  }, [isAdmin, load, active]);

  const run = async (work: () => Promise<void>) => {
    setBusy(true);
    setError('');
    setNotice('');
    try {
      await work();
    } catch (err) {
      setError(failed(err));
    } finally {
      setBusy(false);
    }
  };

  const showKey = () => run(async () => {
    setKey(await hubBackupApi.newKey());
    setAsking(false);
    setTail('');
    setCopied(false);
  });

  const header = (
    <PageHeader
      icon={DatabaseBackup}
      title="Backups"
      description="An encrypted copy of the whole Hub on your nodes, made every night. If this server is lost, one of them brings the Hub back on a new one."
      actions={state?.key_id && state.on && (
        <Button variant="primary" loading={state.running} disabled={state.running || busy || !state.nodes.some(n => n.chosen)} onClick={() => run(async () => setState(await hubBackupApi.run()))}>
          {state.running ? 'Backing up' : 'Back up now'}
        </Button>
      )}
    />
  );
  if (user && !isAdmin) return <div className="space-y-6">{header}<EmptyState>Only admins can see the Hub&apos;s backups.</EmptyState></div>;
  if (!state) return <div className="space-y-6">{header}<EmptyState>{error || 'Loading…'}</EmptyState></div>;

  const chosen = state.nodes.filter(n => n.chosen);
  const waiting = state.nodes.filter(n => n.waiting);
  const hostname = (id: string) => state.nodes.find(n => n.id === id)?.hostname ?? 'removed node';
  const runAt = new Date(Date.UTC(2026, 0, 1, state.run_hour)).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });

  return (
    <div className="space-y-6">
      {header}
      {error && !key && <div className="text-sm text-status-red">{error}</div>}
      {notice && <div className="text-sm text-status-green">{notice}</div>}
      {!state.on && <div className="rounded-md border border-status-yellow/30 bg-status-yellow/10 px-4 py-3 text-sm text-status-yellow">No backups are being made: Hub backup is turned off on the Plugins page.</div>}
      {state.error && <div className="rounded-md border border-status-red/30 bg-status-red/10 px-4 py-3 text-sm text-status-red">The last backup failed: {state.error}</div>}
      {waiting.length > 0 && (
        <div className="rounded-md border border-status-yellow/30 bg-status-yellow/10 px-4 py-3 text-sm text-status-yellow flex flex-wrap items-center justify-between gap-3">
          <span>
            Not heard from since this Hub was restored: {waiting.map(n => n.hostname).join(', ')}. Their apps may still be running, so they are not started elsewhere.
          </span>
          <Button onClick={() => run(async () => setState(await hubBackupApi.stopWaiting()))}>Stop waiting</Button>
        </div>
      )}

      <div className="grid grid-cols-1 lg:grid-cols-2 gap-4">
        <Card
          title="Where they are kept"
          icon={Server}
          description={`The last ${state.keep_daily} days and ${state.keep_weekly} weeks, in ${state.folder} on each node.`}
          actions={<Button variant={chosen.length ? 'secondary' : 'primary'} onClick={() => setNodes(chosen.map(n => n.id))}>{chosen.length ? 'Change' : 'Choose nodes'}</Button>}
        >
          {chosen.length === 0 ? <p className="text-sm text-text-secondary">No nodes chosen yet. Two are better than one.</p> : (
            <ul className="space-y-2 text-sm">
              {chosen.map(n => (
                <li key={n.id} className="flex items-center gap-2 text-text-primary">
                  {n.hostname}
                  {!n.online && <Badge tone="warning">offline</Badge>}
                </li>
              ))}
            </ul>
          )}
        </Card>
        <Card
          title="Recovery key"
          icon={KeyRound}
          description="The only thing that opens a backup. The Hub doesn't have it."
          actions={
            <Button variant={state.key_id || !chosen.length ? 'secondary' : 'primary'} disabled={!chosen.length || !state.on || busy} onClick={() => (state.key_id ? setAsking(true) : showKey())}>
              {state.key_id ? 'Replace' : 'Get the key'}
            </Button>
          }
        >
          <p className="text-sm text-text-secondary">
            {state.key_id
              ? <>In use: <span className="font-mono text-text-primary">{state.key_id}</span>, since {new Date(state.key_at!).toLocaleDateString()}. If you lost it, replace it now.</>
              : chosen.length ? 'Backups start once you have saved it.' : 'Choose nodes first.'}
          </p>
        </Card>
      </div>

      <Card title="Backups" description={state.key_id ? `Every day at ${runAt} your time.` : undefined} flush>
        {state.backups.length === 0 ? (
          <EmptyState>{state.running ? 'The first backup is being made…' : 'None yet.'}</EmptyState>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border">
                  <th className={thClass}>Made</th>
                  <th className={thClass}>Size</th>
                  <th className={thClass}>Copies</th>
                  <th className={thClass}>Key</th>
                  <th className={thClass} />
                </tr>
              </thead>
              <tbody>
                {state.backups.map(b => (
                  <tr key={b.name} className="border-b border-border last:border-0">
                    <td className={tdClass}>
                      <div className="text-text-primary whitespace-nowrap" title={new Date(b.created_at).toLocaleString()}>{formatDistanceToNow(new Date(b.created_at))} ago</div>
                      <div className="text-xs text-text-muted font-mono whitespace-nowrap">{b.name}</div>
                    </td>
                    <td className={`${tdClass} whitespace-nowrap`}>{size(b.size_bytes)}</td>
                    <td className={tdClass}>
                      <div className="flex flex-wrap gap-1.5">
                        {(b.copies ?? []).map(c => (
                          <span key={c.node_id} title={c.error}><Badge tone={COPY[c.status][0]}>{hostname(c.node_id)}: {COPY[c.status][1]}</Badge></span>
                        ))}
                        {!b.copies?.length && <span className="text-xs text-text-muted">on the Hub only</span>}
                      </div>
                    </td>
                    <td className={`${tdClass} font-mono text-xs`}>{b.key_id}{state.key_id && b.key_id !== state.key_id && <span className="text-text-muted"> (older)</span>}</td>
                    <td className={`${tdClass} text-right`}>
                      {b.name === state.local && (
                        <a href={hubBackupApi.downloadUrl(b.name)}><Button variant="ghost" icon={Download}>Download</Button></a>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>

      <Card title="If this server is lost">
        <ol className="list-decimal pl-4 space-y-1.5 text-sm text-text-secondary">
          <li>Point the Hub&apos;s domain at a new Linux server and install the Hub there, with the same domain.</li>
          <li>Copy the newest backup to it from one of the nodes above.</li>
          <li>Run <code className="font-mono text-text-primary">sudo asdl-hub restore &lt;file&gt;</code> and type the recovery key.</li>
          <li>Restart your nodes. Until then they keep looking for the old server, though their apps go on running.</li>
        </ol>
        <p className="text-xs text-text-muted mt-3">
          Not in a backup: data your apps keep on their nodes. To test a downloaded one, on any computer: <code className="font-mono">asdl-hub restore &lt;file&gt; --check</code>
        </p>
      </Card>

      {nodes && (
        <Modal
          title="Keep backups on"
          onClose={() => setNodes(null)}
          footer={
            <>
              <Button variant="ghost" onClick={() => setNodes(null)}>Cancel</Button>
              <Button variant="primary" loading={busy} disabled={busy || !nodes.length} onClick={() => run(async () => { setState(await hubBackupApi.setNodes(nodes)); setNodes(null); })}>Save</Button>
            </>
          }
        >
          <p className="text-xs text-text-secondary">Choose at least two, in different places. They can&apos;t open the backups.</p>
          <div className="space-y-2">
            {state.nodes.map(n => (
              <label key={n.id} className="flex items-center gap-2 text-sm text-text-primary cursor-pointer">
                <input
                  type="checkbox"
                  className="accent-[#f59e0b]"
                  checked={nodes.includes(n.id)}
                  onChange={e => setNodes(e.target.checked ? [...nodes, n.id] : nodes.filter(x => x !== n.id))}
                />
                {n.hostname}
                {!n.online && <Badge tone="warning">offline</Badge>}
              </label>
            ))}
          </div>
          <p className="text-xs text-text-muted">A node you take off keeps the backups it already has.</p>
          {error && <p className="text-xs text-status-red">{error}</p>}
        </Modal>
      )}

      {asking && (
        <Modal
          title="Replace the recovery key?"
          onClose={() => setAsking(false)}
          footer={
            <>
              <Button variant="ghost" onClick={() => setAsking(false)}>Cancel</Button>
              <Button variant="primary" loading={busy} disabled={busy} onClick={showKey}>Get a new key</Button>
            </>
          }
        >
          <p className="text-sm text-text-secondary">New backups will need the new key. The ones already made still need the old one, so keep it for another month.</p>
        </Modal>
      )}

      {key && (
        <Modal
          title="Save your recovery key"
          onClose={() => setKey(null)}
          footer={
            <>
              <Button variant="ghost" onClick={() => setKey(null)}>Cancel</Button>
              <Button
                variant="primary"
                loading={busy}
                disabled={busy || tail.trim().length !== 6}
                onClick={() => run(async () => { setState(await hubBackupApi.confirmKey(tail)); setKey(null); setNotice('Backups are on. The first one is being made.'); })}
              >
                I saved it
              </Button>
            </>
          }
        >
          <p className="text-sm text-text-secondary">
            This is the only time it is shown. Keep it somewhere that is not this Hub or its nodes, such as a password manager.
            <strong className="text-text-primary"> Without it, nobody can open your backups, not even you.</strong>
          </p>
          <div className="flex items-start gap-2 rounded-md border border-border bg-background p-3">
            <code className="font-mono text-sm text-text-primary break-all select-all">{key.recovery_key}</code>
            <Button variant="ghost" icon={Copy} onClick={() => navigator.clipboard?.writeText(key.recovery_key).then(() => setCopied(true))}>{copied ? 'Copied' : 'Copy'}</Button>
          </div>
          <Field label="Type its last 6 characters, from where you saved it">
            <input className={`${inputClass} font-mono uppercase`} maxLength={6} autoComplete="off" value={tail} onChange={e => setTail(e.target.value)} />
          </Field>
          {error && <p className="text-xs text-status-red">{error}</p>}
        </Modal>
      )}
    </div>
  );
}
