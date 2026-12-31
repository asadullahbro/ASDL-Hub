'use client';

import { useState } from 'react';
import Link from 'next/link';
import { Camera, DatabaseBackup, Download, Puzzle, Settings as SettingsIcon } from 'lucide-react';
import { BRAND_PATHS, BrandIcon } from '@/components/plugins/BrandIcons';
import { Badge } from '@/components/ui/Badge';
import { Button } from '@/components/ui/Button';
import { Field, Modal, inputClass } from '@/components/ui/Modal';
import { ApiError } from '@/lib/api';
import { HubPlugin, HubPluginList, hubPluginApi } from '@/lib/hubPlugins';

const ACCESS: Record<string, string> = {
  read: 'See nodes, apps and jobs',
  logs: "Read apps' logs",
  restart: 'Restart apps',
  deploy: 'Redeploy apps and roll them back',
};

const failed = (err: unknown) => (err instanceof Error ? err.message : 'Something went wrong');

const ICONS: Record<string, typeof Puzzle> = { snapshots: Camera, 'hub-backup': DatabaseBackup };

function PluginIcon({ id }: { id: string }) {
  const brand = BRAND_PATHS[id];
  const Icon = ICONS[id] ?? Puzzle;
  return (
    <div className="h-9 w-9 rounded-md border border-border bg-surface-hover flex items-center justify-center flex-shrink-0 text-text-primary">
      {brand ? <BrandIcon path={brand} className="h-5 w-5" /> : <Icon className="h-5 w-5" />}
    </div>
  );
}

function Access({ scopes, open }: { scopes: string[]; open?: boolean }) {
  return (
    <ul className="list-disc pl-4 space-y-1 text-xs text-text-secondary">
      {scopes.map(s => <li key={s}>{ACCESS[s] ?? s}</li>)}
      {open && <li>Receive requests from the internet</li>}
    </ul>
  );
}

// Addresses in a setup step become links.
function Step({ text }: { text: string }) {
  return (
    <li>
      {text.split(/(https:\/\/[^\s]*[^\s.,)])/).map((part, i) =>
        i % 2 ? <a key={i} className="text-accent hover:underline break-all" href={part} target="_blank" rel="noreferrer">{part.replace('https://', '')}</a> : part)}
    </li>
  );
}

type Dialog = { kind: 'install' | 'settings' | 'confirm' | 'remove' | 'update'; id: string } | null;

// HubPluginCards shows plugins of the Hub itself, and installs, sets up, updates and removes them.
export function HubPluginCards({ plugins, onChange }: { plugins: HubPlugin[]; onChange: (list: HubPluginList, notice: string) => void }) {
  const [dialog, setDialog] = useState<Dialog>(null);
  const [values, setValues] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState('');
  const [error, setError] = useState<{ id: string; text: string } | null>(null);
  const current = dialog && plugins.find(p => p.id === dialog.id);

  const openDialog = (kind: NonNullable<Dialog>['kind'], p: HubPlugin) => {
    setError(null);
    // Secrets come masked; an empty box means "keep it".
    setValues(Object.fromEntries((p.settings ?? []).map(f => [f.key, f.secret ? '' : p.values?.[f.key] ?? f.default ?? ''])));
    setDialog({ kind, id: p.id });
  };

  const run = async (p: HubPlugin, work: () => Promise<HubPluginList>, notice: string, after?: (list: HubPluginList) => void) => {
    setBusy(p.id);
    setError(null);
    try {
      const list = await work();
      setDialog(null);
      onChange(list, notice);
      after?.(list);
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) setDialog({ kind: 'confirm', id: p.id });
      setError({ id: p.id, text: failed(err) });
      // An on/off switch may have changed something even though it failed.
      hubPluginApi.list().then(list => onChange(list, '')).catch(() => {});
    } finally {
      setBusy('');
    }
  };

  const close = () => {
    if (busy) return;
    setDialog(null);
    setError(null);
  };

  const save = (p: HubPlugin, confirmed = false) => run(p, () => hubPluginApi.save(p.id, values, confirmed), `${p.name} saved.`);

  const install = (p: HubPlugin) =>
    run(p, () => hubPluginApi.install(p.id), `${p.name} installed.`, list => {
      const now = list.plugins.find(x => x.id === p.id);
      if (now?.settings?.length) openDialog('settings', now);
    });

  return (
    <>
      {plugins.map(p => {
        const working = busy === p.id;
        const links = p.info?.links ?? [];
        return (
          <div key={p.id} className="bg-surface border border-border rounded-lg p-5 flex flex-col gap-4">
            <div className="flex items-start gap-3">
              <PluginIcon id={p.id} />
              <div className="min-w-0">
                <div className="text-sm font-semibold text-text-primary flex flex-wrap items-center gap-2">
                  {p.name}
                  {p.installed && (
                    p.running ? <Badge tone={p.info?.ready ? 'success' : 'warning'}>{p.info?.ready ? 'running' : 'needs setup'}</Badge>
                      : <Badge tone={p.enabled ? 'danger' : 'neutral'}>{p.enabled ? 'not running' : 'turned off'}</Badge>
                  )}
                </div>
                <p className="text-xs text-text-secondary mt-1">{p.description}</p>
              </div>
            </div>

            {p.installed && p.info?.status && (
              <p className="text-xs text-text-primary">
                {p.info.status}
                {links.map(l => (
                  <span key={l.url}> · <a className="text-accent hover:underline" href={l.url} target="_blank" rel="noreferrer">{l.label}</a></span>
                ))}
                {p.page && <span> · <Link className="text-accent hover:underline" href={p.page}>Open</Link></span>}
              </p>
            )}
            {p.problem && (p.enabled || !p.installed) && <p className={`text-xs ${p.installed ? 'text-status-red' : 'text-status-yellow'}`}>{p.problem}</p>}
            {error?.id === p.id && !dialog && <p className="text-xs text-status-red">{error.text}</p>}

            <div className="flex flex-wrap items-center gap-2 mt-auto">
              {!p.installed ? (
                <Button variant="primary" icon={Download} disabled={!!p.problem || !!busy} onClick={() => openDialog('install', p)}>Install</Button>
              ) : (
                <>
                  {!!p.settings?.length && p.running && (
                    <Button variant={p.info?.ready ? undefined : 'primary'} icon={SettingsIcon} disabled={!!busy} onClick={() => openDialog('settings', p)}>
                      {p.info?.ready ? 'Settings' : 'Set up'}
                    </Button>
                  )}
                  {p.update && <Button variant="primary" loading={working && !dialog} disabled={!!busy} onClick={() => openDialog('update', p)}>Update to {p.update}</Button>}
                  <Button
                    loading={working && !dialog}
                    disabled={!!busy}
                    onClick={() => run(p, () => hubPluginApi.setEnabled(p.id, !p.running), `${p.name} turned ${p.running ? 'off' : 'on'}.`)}
                  >
                    {p.running ? 'Turn off' : p.enabled ? 'Try again' : 'Turn on'}
                  </Button>
                  <Button variant="ghost" className="hover:text-status-red" disabled={!!busy} onClick={() => openDialog('remove', p)}>Remove</Button>
                </>
              )}
              <span className="text-xs text-text-muted ml-auto">{p.builtin ? 'part of the Hub' : p.version}</span>
            </div>
          </div>
        );
      })}

      {dialog && current && (
        <Modal
          title={{ install: `Install ${current.name}?`, settings: current.name, confirm: 'Continue anyway?', remove: `Remove ${current.name}?`, update: `Update ${current.name} to ${current.update}?` }[dialog.kind]}
          onClose={close}
          footer={
            <>
              {dialog.kind === 'confirm'
                ? <Button variant="ghost" disabled={!!busy} onClick={() => { setError(null); setDialog({ kind: 'settings', id: current.id }); }}>Back</Button>
                : <Button variant="ghost" disabled={!!busy} onClick={close}>Cancel</Button>}
              {dialog.kind === 'confirm' && <Button variant="danger" loading={!!busy} disabled={!!busy} onClick={() => save(current, true)}>Continue anyway</Button>}
              {dialog.kind === 'install' && <Button variant="primary" loading={!!busy} disabled={!!busy} onClick={() => install(current)}>Install</Button>}
              {dialog.kind === 'update' && (
                <Button variant="primary" loading={!!busy} disabled={!!busy} onClick={() => run(current, () => hubPluginApi.update(current.id), `${current.name} updated.`)}>Update</Button>
              )}
              {dialog.kind === 'remove' && (
                <Button variant="danger" loading={!!busy} disabled={!!busy} onClick={() => run(current, () => hubPluginApi.remove(current.id), `${current.name} removed.`)}>Remove</Button>
              )}
              {dialog.kind === 'settings' && (
                <Button variant="primary" loading={!!busy} disabled={!!busy} onClick={() => save(current)}>Save</Button>
              )}
            </>
          }
        >
          {dialog.kind === 'install' && current.builtin && (
            <p className="text-xs text-text-secondary">This one is part of the Hub, so nothing is downloaded. It adds its own page to the menu.</p>
          )}
          {dialog.kind === 'install' && !current.builtin && (
            <>
              <p className="text-xs text-text-secondary">It is downloaded now and runs on the Hub&apos;s server. It will be able to:</p>
              <Access scopes={current.scopes ?? []} open={current.public} />
            </>
          )}
          {dialog.kind === 'update' && (
            current.new_scopes?.length ? (
              <>
                <p className="text-xs text-text-secondary">The new version will also be able to:</p>
                <Access scopes={current.new_scopes} />
              </>
            ) : <p className="text-xs text-text-secondary">It stops for a moment. If the new version doesn&apos;t start, the current one is kept.</p>
          )}
          {dialog.kind === 'remove' && <p className="text-xs text-text-secondary">{current.remove_note ?? 'Its program and its settings are deleted from the Hub.'}</p>}
          {dialog.kind === 'settings' && (
            <form className="space-y-4" onSubmit={e => { e.preventDefault(); if (!busy) save(current); }}>
              {!current.info?.ready && !!current.setup?.length && (
                <ol className="list-decimal pl-4 space-y-1 text-xs text-text-secondary">{current.setup.map(s => <Step key={s} text={s} />)}</ol>
              )}
              {(current.settings ?? []).map(f => (
                <Field key={f.key} label={`${f.label}${f.secret && current.values?.[f.key] ? ' (leave empty to keep it)' : f.required ? '' : ' (optional)'}`} help={f.help}>
                  <input
                    type={f.secret ? 'password' : 'text'}
                    autoComplete="off"
                    className={inputClass}
                    placeholder={f.placeholder}
                    value={values[f.key] ?? ''}
                    onChange={e => setValues(v => ({ ...v, [f.key]: e.target.value }))}
                  />
                </Field>
              ))}
              <button type="submit" hidden />
            </form>
          )}
          {error?.id === current.id && <p className={`text-xs ${dialog.kind === 'confirm' ? 'text-text-secondary' : 'text-status-red'}`}>{error.text}</p>}
        </Modal>
      )}
    </>
  );
}
