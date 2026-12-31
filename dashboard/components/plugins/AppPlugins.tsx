'use client';

import { useState } from 'react';
import { Plus, Trash2 } from 'lucide-react';
import { useAuth } from '@/components/providers/AuthProvider';
import { Badge } from '@/components/ui/Badge';
import { Button } from '@/components/ui/Button';
import { Field, Modal, inputClass } from '@/components/ui/Modal';
import { api } from '@/lib/api';
import type { Plugin, Project } from '@/types';

const EXAMPLE = `{
  "id": "memcached",
  "name": "Memcached",
  "description": "A small in-memory cache next to the app.",
  "image": "memcached:1.6-alpine",
  "port": 11211,
  "provides": { "MEMCACHED_URL": "{{host}}:{{port}}" }
}`;

const needsForm = (p: Plugin) => !!p.public || (p.vars ?? []).some(v => !v.generate && !v.default);

// AddAppPlugin adds a container like Redis next to one app: pick it, fill in its settings, and the app redeploys.
// Admins can also describe a container of their own here. onChange runs after anything changed.
export function AddAppPlugin({ project, plugins, onClose, onChange }: { project: Project; plugins: Plugin[]; onClose: () => void; onChange: (notice: string) => void | Promise<void> }) {
  const { user } = useAuth();
  const isAdmin = user?.role === 'admin';
  const [picked, setPicked] = useState<Plugin | null>(null);
  const [vars, setVars] = useState<Record<string, string>>({});
  const [domain, setDomain] = useState('');
  const [path, setPath] = useState('');
  const [manifest, setManifest] = useState<string | null>(null); // being written
  const [removing, setRemoving] = useState<Plugin | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const run = async (work: () => Promise<unknown>, notice: string, after: () => void) => {
    setBusy(true);
    setError('');
    try {
      await work();
      await onChange(notice);
      after();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Something went wrong');
    } finally {
      setBusy(false);
    }
  };

  const back = () => {
    setPicked(null);
    setManifest(null);
    setRemoving(null);
    setError('');
  };

  const pick = (p: Plugin) => {
    setError('');
    setPicked(p);
    setVars(Object.fromEntries((p.vars ?? []).map(v => [v.key, v.default ?? ''])));
    setDomain('');
    setPath('');
  };

  const attach = (p: Plugin) =>
    run(
      () => api.attachPlugin(project.id, p.id, Object.entries(needsForm(p) ? vars : {}).filter(([, v]) => v !== '').map(([key, value]) => ({ key, value })), p.public ? { domain: domain.trim(), route_path: path.trim() } : {}),
      `${p.name} added to ${project.name}; it's redeploying.`,
      onClose,
    );

  const addCustom = () => {
    let parsed: unknown;
    try {
      parsed = JSON.parse(manifest ?? '');
    } catch {
      setError('That is not valid JSON.');
      return;
    }
    run(() => api.addCustomPlugin(parsed), 'Plugin added to the list.', back);
  };

  const problem = error && <p className="text-xs text-status-red">{error}</p>;

  if (removing) {
    return (
      <Modal
        title={`Remove ${removing.name} from the list?`}
        onClose={onClose}
        footer={
          <>
            <Button variant="ghost" onClick={back}>Back</Button>
            <Button variant="danger" loading={busy} disabled={busy} onClick={() => run(() => api.removeCustomPlugin(removing.id), `${removing.name} removed from the list.`, back)}>Remove</Button>
          </>
        }
      >
        <p className="text-sm text-text-secondary">It can&apos;t be added to apps any more.</p>
        {problem}
      </Modal>
    );
  }

  if (manifest !== null) {
    return (
      <Modal
        title="Make your own app plugin"
        size="lg"
        onClose={onClose}
        footer={
          <>
            <Button variant="ghost" onClick={back}>Back</Button>
            <Button variant="primary" loading={busy} disabled={busy} onClick={addCustom}>Save</Button>
          </>
        }
      >
        <p className="text-xs text-text-secondary">
          Describe the container in JSON. In <code>provides</code>, <code>command</code>, <code>env</code> and <code>files</code> you can use{' '}
          <code>{'{{host}}'}</code> (the plugin&apos;s name in the app&apos;s network), <code>{'{{port}}'}</code> and{' '}
          <code>{'{{var.KEY}}'}</code> for settings declared in <code>vars</code> (e.g.{' '}
          <code>{'{"key": "password", "label": "Password", "secret": true, "generate": 32}'}</code>). The Hub only stores this description;
          the image is downloaded only on nodes that run it.
        </p>
        <textarea rows={14} value={manifest} onChange={e => setManifest(e.target.value)} spellCheck={false} className={`${inputClass} h-auto py-2 text-xs font-mono`} />
        {problem}
      </Modal>
    );
  }

  if (picked) {
    return (
      <Modal
        title={`Add ${picked.name} to ${project.name}?`}
        onClose={onClose}
        footer={
          <>
            <Button variant="ghost" onClick={back}>Back</Button>
            <Button variant="primary" loading={busy} disabled={busy} onClick={() => attach(picked)}>Add plugin</Button>
          </>
        }
      >
        {needsForm(picked) && (picked.vars ?? []).map(v => (
          <Field key={v.key} label={`${v.label}${v.generate ? ' (leave empty to generate)' : v.required ? '' : ' (optional)'}`}>
            <input
              type={v.secret ? 'password' : 'text'}
              autoComplete="off"
              value={vars[v.key] ?? ''}
              onChange={e => setVars(x => ({ ...x, [v.key]: e.target.value }))}
              className={`${inputClass} font-mono`}
            />
          </Field>
        ))}
        {picked.public && (
          <div className="grid grid-cols-2 gap-3">
            <Field label="Domain">
              <input value={domain} placeholder="db.example.com" onChange={e => setDomain(e.target.value)} className={`${inputClass} font-mono`} />
            </Field>
            <Field label="Path (optional)">
              <input value={path} placeholder="/rest/v1/" onChange={e => setPath(e.target.value)} className={`${inputClass} font-mono`} />
            </Field>
          </div>
        )}
        <p className="text-xs text-text-secondary">
          {project.name} is redeployed with it{Object.keys(picked.provides ?? {}).length > 0 && <> and gets <span className="font-mono text-text-primary">{Object.keys(picked.provides ?? {}).join(', ')}</span></>}.
          {needsForm(picked) && ' Secret values are stored encrypted.'}
        </p>
        {problem}
      </Modal>
    );
  }

  return (
    <Modal
      title={`Add a plugin to ${project.name}`}
      size="lg"
      onClose={onClose}
      footer={isAdmin && <Button icon={Plus} onClick={() => { setError(''); setManifest(EXAMPLE); }}>Make your own</Button>}
    >
      <p className="text-xs text-text-secondary">A plugin is a container that runs next to the app, on the same node, and moves with it.</p>
      <ul className="divide-y divide-border -my-1">
        {plugins.map(p => {
          const used = p.attached_to.includes(project.name);
          return (
            <li key={p.id} className="flex items-start justify-between gap-4 py-3">
              <div className="min-w-0">
                <div className="text-sm font-medium text-text-primary flex flex-wrap items-center gap-2">
                  {p.name}
                  {!p.builtin && <Badge>custom</Badge>}
                  {p.public && <Badge tone="info">public</Badge>}
                </div>
                <p className="text-xs text-text-secondary mt-0.5">{p.description}</p>
                <p className="text-xs text-text-muted font-mono mt-1 break-all">{p.image}</p>
              </div>
              <div className="flex items-center gap-1 flex-shrink-0">
                {isAdmin && !p.builtin && p.attached_to.length === 0 && (
                  <Button variant="ghost" icon={Trash2} aria-label={`Remove ${p.name} from the list`} className="hover:text-status-red" onClick={() => { setError(''); setRemoving(p); }} />
                )}
                {used ? <Badge tone="success">added</Badge> : <Button icon={Plus} onClick={() => pick(p)}>Add</Button>}
              </div>
            </li>
          );
        })}
      </ul>
    </Modal>
  );
}
