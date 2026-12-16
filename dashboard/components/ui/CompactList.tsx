'use client';

import { ReactNode, useState } from 'react';

export const COMPACT_LIMIT = 5;

// useCompact keeps a long, newest-first list short: it returns the first `limit` items until the reader expands it.
export function useCompact<T>(items: T[], limit = COMPACT_LIMIT) {
  const [expanded, setExpanded] = useState(false);
  const hidden = Math.max(0, items.length - limit);
  return {
    visible: expanded || hidden === 0 ? items : items.slice(0, limit),
    hidden,
    expanded,
    toggle: () => setExpanded(v => !v),
  };
}

// ShowMore is the "Show N more" / "Show less" button that goes under a compacted list.
export function ShowMore({
  hidden,
  expanded,
  onToggle,
  className = '',
}: {
  hidden: number;
  expanded: boolean;
  onToggle: () => void;
  className?: string;
}) {
  if (hidden === 0) return null;
  return (
    <div className={`flex justify-center pt-2 ${className}`}>
      <button
        type="button"
        aria-expanded={expanded}
        onClick={onToggle}
        className="px-3 py-1.5 text-xs text-text-secondary hover:text-text-primary hover:bg-surface-hover rounded-md transition-colors"
      >
        {expanded ? 'Show less' : `Show ${hidden} more`}
      </button>
    </div>
  );
}

// CompactList renders the latest `limit` items (the caller passes them newest first) with a show more control.
export function CompactList<T>({
  items,
  limit = COMPACT_LIMIT,
  children,
  className = '',
}: {
  items: T[];
  limit?: number;
  children: (visible: T[]) => ReactNode;
  className?: string;
}) {
  const c = useCompact(items, limit);
  return (
    <>
      {children(c.visible)}
      <ShowMore hidden={c.hidden} expanded={c.expanded} onToggle={c.toggle} className={className} />
    </>
  );
}
