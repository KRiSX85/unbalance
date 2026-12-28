import { describe, expect, it } from 'vitest';

import {
  formatArrayGate,
  formatScheduleDescription,
  formatScheduleResult,
  normalizeScheduleFrequency,
  SCHEDULE_ENABLE_WARNING,
} from '~/helpers/auto-gather-schedule-ui';

describe('schedule UI helpers', () => {
  it('formats skipped dry-run clearly', () => {
    expect(formatScheduleResult('skipped_dry_run')).toContain('Global Dry Run');
  });

  it('formats array-busy skips with the reason', () => {
    const text = formatScheduleResult(
      'skipped_array_busy',
      'parity check, sync or rebuild is running or paused (mdResync=0, mdResyncPos=7)',
    );
    expect(text).toContain('array busy');
    expect(text).toContain('mdResyncPos=7');
  });

  it('formats stopped with the server-provided reason', () => {
    expect(formatScheduleResult('stopped', 'array busy: Mover is running — 1 shows, 2.0 GB moved')).toBe(
      'Stopped — array busy: Mover is running — 1 shows, 2.0 GB moved',
    );
  });

  it('formats the array gate indicator', () => {
    expect(formatArrayGate(null)).toContain('unknown');
    expect(formatArrayGate({ busy: false })).toContain('Array ready');
    expect(formatArrayGate({ busy: true, reason: 'array disk not healthy: disk7: DISK_DSBL' })).toBe(
      'Array busy — array disk not healthy: disk7: DISK_DSBL',
    );
  });

  it('formats completed with detail', () => {
    expect(formatScheduleResult('completed', '2 shows, 1.5 GB moved')).toBe(
      'Completed — 2 shows, 1.5 GB moved',
    );
  });

  it('warns that scheduling is unattended and does not mutate DRY_RUN', () => {
    expect(SCHEDULE_ENABLE_WARNING.toLowerCase()).toContain('unattended');
    expect(SCHEDULE_ENABLE_WARNING.toLowerCase()).toContain('never changed');
  });

  it('defaults missing frequency to weekly', () => {
    expect(normalizeScheduleFrequency(undefined)).toBe('weekly');
    expect(normalizeScheduleFrequency('')).toBe('weekly');
    expect(normalizeScheduleFrequency('monthly')).toBe('monthly');
  });

  it('formats weekly schedule description with weekday controls implied', () => {
    expect(
      formatScheduleDescription({
        frequency: 'weekly',
        weekdays: [3],
        hour: 3,
        minute: 0,
      }),
    ).toBe('Weekly — Wednesday at 03:00 server local');
  });

  it('formats monthly schedule description with day-of-month', () => {
    expect(
      formatScheduleDescription({
        frequency: 'monthly',
        monthlyDay: 15,
        hour: 3,
        minute: 0,
      }),
    ).toBe('Monthly — day 15 at 03:00 server local');
  });

  it('treats frequency change on armed schedule as a material UI dirty field', () => {
    // Helper contract used by Settings: normalize before comparing dirty state.
    expect(normalizeScheduleFrequency('weekly')).not.toBe(
      normalizeScheduleFrequency('monthly'),
    );
  });
});
