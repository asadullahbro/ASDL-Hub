'use client';

import { useEffect, useState } from 'react';
import Link from 'next/link';
import { Plus, Puzzle } from 'lucide-react';
import { HubPluginCards } from '@/components/plugins/HubPlugins';
import { NotificationPlugins } from '@/components/plugins/NotificationPlugins';
import { useAuth } from '@/components/providers/AuthProvider';
import { Button } from '@/components/ui/Button';
import { EmptyState } from '@/components/ui/Card';
import { Modal, inputClass } from '@/components/ui/Modal';
import { PageHeader } from '@/components/ui/PageHeader';
import { Tabs } from '@/components/ui/Tabs';
import { api } from '@/lib/api';
import { HubPluginList, hubPluginApi } from '@/lib/hubPlugins';

const NOTIFY_EXAMPLE = `{
  "id": "google-chat",
  "name": "Google Chat",
  "description": "Posts to a Google Chat space through an incoming webhook.",
  "fields": [
    { "key": "url", "label": "Webhook URL", "secret": true, "required": true }
  ],
  "request": {
    "url": "{{.config.url}}",
    "body": "{\\"text\\": {{json .text}}}"
  }
}`;

type Tab = 'browse' | 'installed' | 'notifications';

// Plugins of the Hub itself. The ones that run next to an app are added under Projects.
export default function PluginsPage() {
  const { user } = useAuth();
  const isAdmin = user?.role === 'admin';
  const [tab, setTab] = useState<Tab>('browse');
  const [hub, setHub] = useState<HubPluginList | null>(null);
  const [notifyReload, setNotifyReload] = useState(0);
  const [manifest, setManifest] = useState<string | null>(null); // a notification plugin being written
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  useEffect(() => {
    if (isAdmin) hubPluginApi.list().then(setHub).catch(err => setHub({ plugins: [], catalog_error: err instanceof Error ? err.message : 'failed' }));
  }, [isAdmin]);

  // Links (e.g. from a test notification) open a tab: /plugins?tab=notifications.
  useEffect(() => {
    const t = new URLSearchParams(window.location.search).get('tab');
    if (t === 'notifications' || t === 'installed') setTab(t);
  }, []);

  const showTab = (t: Tab) => {
    setTab(t);
    setError(null);
    setNotice(null);
    window.history.replaceState(null, '', t === 'browse' ? '/plugins' : `/plugins?tab=${t}`);
  };

  const hubChanged = (list: HubPluginList, message: string) => {
    setHub(list);
    setError(null);
    if (message) setNotice(message);
    setNotifyReload(n => n + 1); // a plugin can add a kind of notification channel
  };

  const addNotification = async () => {
    setError(null);
    try {
      await api.addNotificationPlugin(JSON.parse(manifest ?? ''));
      setManifest(null);
      setNotice('Notification plugin added; add it as a channel below.');
      setNotifyReload(n => n + 1);
    } catch (err) {
      setError(err instanceof SyntaxError ? 'That is not valid JSON.' : err instanceof Error ? err.message : 'Something went wrong');
    }
  };

  if (user && !isAdmin) {
    return (
      <div className="space-y-6">
        <PageHeader icon={Puzzle} title="Plugins" description="Extras for the Hub itself, managed by admins." />
        <EmptyState>
          Looking for Redis and the like? Add them to an app under <Link className="text-accent hover:underline" href="/projects">Projects</Link>.
        </EmptyState>
      </div>
    );
  }

  const plugins = (hub?.plugins ?? []).filter(p => tab !== 'installed' || p.installed);
  return (
    <div className="space-y-6">
      <PageHeader
        icon={Puzzle}
        title="Plugins"
        description={
          tab === 'notifications'
            ? 'Get told about failed deploys, apps going down and nodes going offline, on Discord, Slack, Telegram, ntfy, email or a webhook.'
            : 'Extras for the Hub, added when you need them. Plugins for an app, like Redis, are under Projects.'
        }
        actions={tab === 'notifications' && <Button variant="primary" icon={Plus} onClick={() => { setError(null); setManifest(NOTIFY_EXAMPLE); }}>Custom plugin</Button>}
      />

      <Tabs tabs={[['browse', 'Browse'], ['installed', 'Installed'], ['notifications', 'Notifications']] as const} value={tab} onChange={showTab} />

      {error && manifest === null && <div className="text-sm text-status-red">{error}</div>}
      {notice && <div className="text-sm text-status-green">{notice}</div>}

      {tab === 'notifications' ? (
        <NotificationPlugins reloadKey={notifyReload} />
      ) : (
        <>
          {hub?.catalog_error && <p className="text-xs text-status-yellow">Plugins to download can&apos;t be listed right now: {hub.catalog_error}</p>}
          {!hub ? <EmptyState>Loading…</EmptyState> : plugins.length === 0 ? (
            <EmptyState>
              Nothing installed yet. <button className="text-accent hover:underline" onClick={() => showTab('browse')}>Browse plugins</button>
            </EmptyState>
          ) : (
            <div className="grid grid-cols-1 lg:grid-cols-2 gap-4">
              <HubPluginCards plugins={plugins} onChange={hubChanged} />
            </div>
          )}
        </>
      )}

      {manifest !== null && (
        <Modal
          title="Add a custom notification plugin"
          size="lg"
          onClose={() => setManifest(null)}
          footer={
            <>
              <Button variant="ghost" onClick={() => setManifest(null)}>Cancel</Button>
              <Button variant="primary" onClick={addNotification}>Add plugin</Button>
            </>
          }
        >
        <p className="text-xs text-text-secondary">
          Describe the service&apos;s settings in <code>fields</code> and the request to send in <code>request</code>{' '}
          (<code>method</code>, <code>url</code>, <code>headers</code>, <code>body</code>). They are Go templates:{' '}
          <code>{'{{.title}}'}</code>, <code>{'{{.message}}'}</code>, <code>{'{{.text}}'}</code> (everything as plain text),{' '}
          <code>{'{{.url}}'}</code>, <code>{'{{.level}}'}</code>, <code>{'{{.emoji}}'}</code>, <code>{'{{.color}}'}</code>,{' '}
          <code>{'{{.event}}'}</code>, <code>{'{{.project}}'}</code>, <code>{'{{.node}}'}</code> and <code>{'{{.config.KEY}}'}</code> for a
          field. Wrap text in <code>{'{{json …}}'}</code> inside a JSON body so it is quoted and escaped. Use the same id again to replace a
          plugin.
        </p>
          <textarea rows={14} value={manifest} onChange={e => setManifest(e.target.value)} spellCheck={false} className={`${inputClass} h-auto py-2 text-xs font-mono`} />
          {error && <p className="text-xs text-status-red">{error}</p>}
        </Modal>
      )}
    </div>
  );
}
