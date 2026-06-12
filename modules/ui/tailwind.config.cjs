// SPDX-License-Identifier: AGPL-3.0-or-later
/** @type {import('tailwindcss').Config} */
module.exports = {
  content: ['./src/**/*.{html,js,svelte,ts}', './.storybook/**/*.{js,ts,svelte}'],
  darkMode: 'class',
  theme: {
    extend: {
      colors: {
        bg: {
          base: 'var(--bg-base)',
          surface: 'var(--bg-surface)',
          'surface-2': 'var(--bg-surface-2)',
          'surface-3': 'var(--bg-surface-3)',
          grid: 'var(--bg-grid)',
        },
        border: {
          subtle: 'var(--border-subtle)',
          DEFAULT: 'var(--border-default)',
          strong: 'var(--border-strong)',
          bracket: 'var(--border-bracket)',
        },
        text: {
          primary: 'var(--text-primary)',
          secondary: 'var(--text-secondary)',
          tertiary: 'var(--text-tertiary)',
          disabled: 'var(--text-disabled)',
        },
        accent: {
          DEFAULT: 'var(--accent)',
          hover: 'var(--accent-hover)',
          dim: 'var(--accent-dim)',
          glow: 'var(--accent-glow)',
        },
        success: {
          DEFAULT: 'var(--success)',
          dim: 'var(--success-dim)',
        },
        warning: {
          DEFAULT: 'var(--warning)',
          dim: 'var(--warning-dim)',
        },
        danger: {
          DEFAULT: 'var(--danger)',
          dim: 'var(--danger-dim)',
        },
        info: {
          DEFAULT: 'var(--info)',
          dim: 'var(--info-dim)',
        },
        pitr: 'var(--pitr-marker)',
        'backup-full': 'var(--backup-full)',
        'backup-delta': 'var(--backup-delta)',
        'wal-archive': 'var(--wal-archive)',
      },
      fontFamily: {
        mono: ['JetBrains Mono', 'IBM Plex Mono', 'Geist Mono', 'ui-monospace', 'monospace'],
        sans: ['Geist', 'IBM Plex Sans', '-apple-system', 'sans-serif'],
        display: ['JetBrains Mono', 'IBM Plex Mono', 'monospace'],
      },
      fontSize: {
        xs: ['11px', '1.4'],
        sm: ['12px', '1.5'],
        base: ['13px', '1.55'],
        md: ['14px', '1.55'],
        lg: ['16px', '1.5'],
        xl: ['20px', '1.4'],
        '2xl': ['28px', '1.2'],
        '3xl': ['40px', '1.1'],
      },
      borderRadius: {
        none: '0',
        sm: '2px',
        DEFAULT: '4px',
        md: '6px',
      },
      spacing: {
        1: '4px',
        2: '8px',
        3: '12px',
        4: '16px',
        5: '20px',
        6: '24px',
        8: '32px',
        10: '40px',
        12: '48px',
        16: '64px',
      },
      transitionTimingFunction: {
        zerobyte: 'cubic-bezier(0.16, 1, 0.3, 1)',
      },
    },
  },
  plugins: [],
};
