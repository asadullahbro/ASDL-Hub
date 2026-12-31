'use client';

import { createContext, useCallback, useContext, useState } from 'react';
import { CheckCircle2, TriangleAlert, X } from 'lucide-react';

// A message above the page, for the outcome of something that also leaves the page (removing a node, say). It
// stays until it is closed, because it can hold a command to run.

type Notice = { type: 'ok' | 'warn'; msg: string } | null;

const NoticeContext = createContext<(type: 'ok' | 'warn', msg: string) => void>(() => {});

export function NoticeProvider({ children }: { children: React.ReactNode }) {
  const [notice, setNotice] = useState<Notice>(null);
  const show = useCallback((type: 'ok' | 'warn', msg: string) => setNotice({ type, msg }), []);
  const Icon = notice?.type === 'ok' ? CheckCircle2 : TriangleAlert;
  return (
    <NoticeContext.Provider value={show}>
      {/* Always there, so screen readers announce what appears in it. */}
      <div role="status">
        {notice && (
          <div
            className={`mb-4 flex items-center gap-3 rounded-lg border px-4 py-2.5 text-xs text-text-primary ${
              notice.type === 'ok' ? 'border-status-green/30 bg-status-green/10' : 'border-status-yellow/30 bg-status-yellow/10'
            }`}
          >
            <Icon className={`h-4 w-4 flex-shrink-0 ${notice.type === 'ok' ? 'text-status-green' : 'text-status-yellow'}`} />
            <span className="flex-1 min-w-0">{notice.msg}</span>
            <button onClick={() => setNotice(null)} aria-label="Dismiss" className="flex-shrink-0 text-text-secondary hover:text-text-primary p-1">
              <X className="h-4 w-4" />
            </button>
          </div>
        )}
      </div>
      {children}
    </NoticeContext.Provider>
  );
}

export function useNotice() {
  return useContext(NoticeContext);
}
