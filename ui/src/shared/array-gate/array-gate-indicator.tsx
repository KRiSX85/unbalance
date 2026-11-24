import React from 'react';

import { Api } from '~/api';
import { ArrayGateView, formatArrayGate } from '~/helpers/auto-gather-schedule-ui';

const REFRESH_MS = 30_000;

/**
 * Read-only array readiness for real Auto Gather (parity activity, disk
 * health, Mover). It never starts or changes anything; the server re-checks
 * the same gate before every real move.
 */
export const ArrayGateIndicator: React.FunctionComponent = () => {
  const [gate, setGate] = React.useState<ArrayGateView | null>(null);
  const [error, setError] = React.useState('');

  React.useEffect(() => {
    let cancelled = false;
    const load = () => {
      Api.getAutoGatherArrayGate()
        .then((next) => {
          if (!cancelled) {
            setGate(next);
            setError('');
          }
        })
        .catch((e) => {
          if (!cancelled) {
            setError(e instanceof Error ? e.message : 'Unable to check array readiness');
          }
        });
    };
    load();
    const timer = window.setInterval(load, REFRESH_MS);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, []);

  if (error) {
    return (
      <div className="rounded border border-slate-300 dark:border-slate-700 px-3 py-2 text-sm text-slate-600 dark:text-gray-400">
        Array readiness unavailable: {error}
      </div>
    );
  }

  const busy = !!gate?.busy;
  const tone = gate
    ? busy
      ? 'border-amber-300 bg-amber-50 text-amber-900 dark:border-amber-700 dark:bg-amber-950/40 dark:text-amber-200'
      : 'border-emerald-300 bg-emerald-50 text-emerald-900 dark:border-emerald-800 dark:bg-emerald-950/40 dark:text-emerald-200'
    : 'border-slate-300 dark:border-slate-700 text-slate-600 dark:text-gray-400';

  return (
    <div className={`rounded border px-3 py-2 text-sm ${tone}`} role="status">
      {formatArrayGate(gate)}
      {busy && (
        <div className="text-xs mt-0.5 opacity-80">
          Real Auto Gather (scheduled or manual) will not start until this clears.
        </div>
      )}
    </div>
  );
};
