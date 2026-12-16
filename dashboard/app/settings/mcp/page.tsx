'use client';

import { CompactList } from '@/components/ui/CompactList';
import { useEffect, useState } from 'react';
import { formatDistanceToNow } from 'date-fns';
import { Card } from '@/components/ui/Card';
import { Button } from '@/components/ui/Button';
import { Badge } from '@/components/ui/Badge';
import { AdminOnly, Input, List, Row, failed, useSettingsToast } from '@/components/settings/common';
import { api } from '@/lib/api';
import { MCPScope, MCPToken } from '@/types';

const EXPIRY = [
  { days: 0, label: 'Never' },
  { days: 7, label: '7 days' },
  { days: 30, label: '30 days' },
  { days: 90, label: '90 days' },
];

const st = (t: MCPToken) => stateOf(t).label;
const ago = (iso: string) => `${formatDistanceToNow(new Date(iso))} ago`;

function stateOf(t: MCPToken): { label: string; tone: 'success' | 'warning' } {
  if (t.expires_at && new Date(t.expires_at) < new Date()) return { label: 'expired', tone: 'warning' };
  return { label: 'active', tone: 'success' };
}

function MCPCard() {
  const { toast } = useSettingsToast();
  const [tokens, setTokens] = useState<MCPToken[]>([]);
  const [scopes, setScopes] = useState<MCPScope[]>([]);
  const [apps, setApps] = useState<string[]>([]);
  const [name, setName] = useState('');
  const [picked, setPicked] = useState<string[]>(['read']);   // least access unless chosen otherwise
  const [onlyApps, setOnlyApps] = useState<string[]>([]);
  const [days, setDays] = useState(30);
  const [created, setCreated] = useState<{ name: string; token: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [typed, setTyped] = useState('');

  const load = () => api.listMCPTokens().then(r => { setTokens(r.tokens); setScopes(r.scopes); }).catch(() => {});
  useEffect(() => {
    load();
    api.getProjects(1, 500).then(r => setApps(r.data.map(p => p.name).sort())).catch(() => {});
  }, []);

  const wantsExec = picked.includes('exec');
  const wholeNode = picked.includes('maintenance') || wantsExec;   // works on nodes, so it can't be limited to apps
  const toggle = (list: string[], v: string) => (list.includes(v) ? list.filter(x => x !== v) : [...list, v]);
  const endpoint = typeof window !== 'undefined' ? `${window.location.origin}/mcp` : '/mcp';

  const create = async () => {
    setBusy(true);
    try {
      const res = await api.createMCPToken({ name: name.trim(), scopes: picked, apps: wholeNode ? [] : onlyApps, expires_days: days, acknowledge_exec: wantsExec && typed === 'RUN COMMANDS' });
      setCreated({ name: name.trim(), token: res.token });
      setName(''); setPicked(['read']); setOnlyApps([]); setTyped('');
      load();
    } catch (err) {
      toast('err', failed(err));
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (t: MCPToken) => {
    try {
      await api.revokeMCPToken(t.id);
      toast('ok', st(t) === 'active' ? `${t.name} revoked; you can use that name again` : `${t.name} removed`);
      load();
    } catch (err) {
      toast('err', failed(err));
    }
  };

  const copy = (text: string) => { navigator.clipboard.writeText(text); toast('ok', 'Copied'); };
  const claudeCode = created && `claude mcp add --transport http --scope user hub ${endpoint} --header "Authorization: Bearer ${created.token}"`;

  return (
    <>
      <Card title="Connected assistants" description="Tokens that let an AI assistant such as Claude use this Hub's MCP endpoint. Each token only gets the tools its scopes allow.">
        <div className="space-y-3">
          {tokens.length === 0 ? (
            <p className="text-sm text-text-secondary">No tokens yet.</p>
          ) : (
            <CompactList items={tokens}>{visible => (
<List>
              {visible.map(t => {
                const st = stateOf(t);
                return (
                  <Row key={t.id}>
                    <div className="flex-1 min-w-0 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-xs font-medium text-text-primary">{t.name}</span>
                        <Badge tone={st.tone}>{st.label}</Badge>
                        {t.scopes.map(s => <Badge key={s} tone="neutral">{s}</Badge>)}
                      </div>
                      <div className="text-xs text-text-secondary">
                        {t.apps.length ? `Only ${t.apps.join(', ')}` : 'All apps'} ·{' '}
                        {t.expires_at ? `expires ${new Date(t.expires_at).toLocaleDateString()}` : 'never expires'} ·{' '}
                        {t.last_used_at ? `used ${ago(t.last_used_at)}` : 'never used'} · {t.calls} calls · made by {t.created_by || 'unknown'}
                      </div>
                    </div>
                    <Button variant="danger" onClick={() => revoke(t)}>{st.label === 'active' ? 'Revoke' : 'Remove'}</Button>
                  </Row>
                );
              })}
            </List>
)}</CompactList>
          )}

          {created && (
            <div className="bg-status-green/5 border border-status-green/20 rounded-md p-3 space-y-3">
              <p className="text-xs text-status-green">Token &quot;{created.name}&quot; made. Copy it now: it won&apos;t be shown again.</p>
              <code className="text-xs text-text-primary font-mono break-all block">{created.token}</code>
              <div className="flex flex-wrap gap-2">
                <Button onClick={() => copy(created.token)}>Copy token</Button>
                <Button onClick={() => copy(claudeCode!)}>Copy Claude Code command</Button>
                <Button variant="ghost" onClick={() => setCreated(null)}>Done</Button>
              </div>
              <p className="text-xs text-text-secondary">
                Address: <code className="font-mono">{endpoint}</code>. For claude.ai or the phone app: add a custom connector with this address,
                choose &quot;No sign-in&quot;, and add the header <code className="font-mono">Authorization: Bearer &lt;token&gt;</code>.
              </p>
            </div>
          )}
        </div>
      </Card>

      <Card title="Make a token" description="Give it as little as it needs. Environment variable values are never exposed to any token.">
        <form className="space-y-4" onSubmit={e => { e.preventDefault(); if (name.trim() && picked.length) create(); }}>
          <Input placeholder="Name e.g. claude-laptop" value={name} onChange={e => setName(e.target.value)} />

          <fieldset className="space-y-2">
            <legend className="text-xs font-medium text-text-primary mb-1">What can it do?</legend>
            {scopes.map(s => (
              <label key={s.name} className={`flex items-start gap-2 rounded-md border p-2.5 cursor-pointer ${picked.includes(s.name) ? 'border-accent bg-accent/5' : 'border-border'}`}>
                <input type="checkbox" className="mt-0.5" checked={picked.includes(s.name)} onChange={() => setPicked(p => toggle(p, s.name))} />
                <span>
                  <span className="block text-xs font-medium text-text-primary">{s.name}</span>
                  <span className="block text-xs text-text-secondary">{s.gives}</span>
                  {s.risk !== 'none' && <span className="block text-xs text-status-yellow">Risk: {s.risk}</span>}
                </span>
              </label>
            ))}
          </fieldset>

          <fieldset className="space-y-2">
            <legend className="text-xs font-medium text-text-primary mb-1">Which apps?</legend>
            {wholeNode ? (
              <p className="text-xs text-text-secondary">Maintenance changes whole nodes, so this token works on all apps.</p>
            ) : (
              <>
                <p className="text-xs text-text-secondary">{onlyApps.length ? 'Only the ticked apps.' : 'None ticked: every app.'}</p>
                <div className="flex flex-wrap gap-2">
                  {apps.map(a => (
                    <label key={a} className={`flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs cursor-pointer ${onlyApps.includes(a) ? 'border-accent bg-accent/5' : 'border-border'}`}>
                      <input type="checkbox" checked={onlyApps.includes(a)} onChange={() => setOnlyApps(l => toggle(l, a))} />
                      {a}
                    </label>
                  ))}
                </div>
              </>
            )}
          </fieldset>

          <fieldset>
            <legend className="text-xs font-medium text-text-primary mb-1">Expires</legend>
            <div className="flex flex-wrap gap-2">
              {EXPIRY.map(o => (
                <label key={o.days} className={`flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs cursor-pointer ${days === o.days ? 'border-accent bg-accent/5' : 'border-border'}`}>
                  <input type="radio" name="expiry" checked={days === o.days} onChange={() => setDays(o.days)} />
                  {o.label}
                </label>
              ))}
            </div>
          </fieldset>

          {wantsExec && (
            <div className="rounded-md border border-status-red/40 bg-status-red/10 p-3 space-y-2">
              <p className="text-xs font-semibold text-status-red">Danger: this lets the assistant run ANY command as root on every node.</p>
              <p className="text-xs text-text-secondary">
                It can read every secret, delete data, stop apps and break the Hub itself. A leaked token means someone else can do all of that.
                Use a short expiry, revoke it when you are done, and keep the assistant set to ask you before each tool call.
              </p>
              <p className="text-xs text-text-secondary">Type <code className="font-mono">RUN COMMANDS</code> to confirm:</p>
              <Input value={typed} onChange={e => setTyped(e.target.value)} placeholder="RUN COMMANDS" />
            </div>
          )}

          <Button variant="primary" type="submit" disabled={busy || !name.trim() || !picked.length || (wantsExec && typed !== 'RUN COMMANDS')}>Generate token</Button>
        </form>
      </Card>
    </>
  );
}

export default function MCPSettings() {
  return (
    <AdminOnly>
      <MCPCard />
    </AdminOnly>
  );
}
