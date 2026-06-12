// SPDX-License-Identifier: AGPL-3.0-or-later
// Static icon registry. Button/Input accept an icon by kebab-case name and
// look it up here. Previously they did `import * as icons from
// 'lucide-svelte'` + a dynamic `icons[name]` lookup, which defeats Vite's
// tree-shaking (the dynamic index access forces the whole ~1500-icon barrel
// into every page bundle). Explicit per-icon imports below let the bundler
// keep only what's actually referenced. Add an entry here when a new icon
// name is passed to Button/Input.
import type { ComponentType } from 'svelte';

import Archive from 'lucide-svelte/icons/archive';
import Bookmark from 'lucide-svelte/icons/bookmark';
import Check from 'lucide-svelte/icons/check';
import ChevronUp from 'lucide-svelte/icons/chevron-up';
import CircleHelp from 'lucide-svelte/icons/circle-help';
import Code from 'lucide-svelte/icons/code';
import Diff from 'lucide-svelte/icons/diff';
import Download from 'lucide-svelte/icons/download';
import ExternalLink from 'lucide-svelte/icons/external-link';
import Play from 'lucide-svelte/icons/play';
import Plus from 'lucide-svelte/icons/plus';
import RotateCcw from 'lucide-svelte/icons/rotate-ccw';
import ScrollText from 'lucide-svelte/icons/scroll-text';
import Search from 'lucide-svelte/icons/search';
import Settings2 from 'lucide-svelte/icons/settings-2';
import ShieldCheck from 'lucide-svelte/icons/shield-check';
// lucide renamed terminal-square → square-terminal; both caller keys map
// to this single component below.
import SquareTerminal from 'lucide-svelte/icons/square-terminal';
import Trash from 'lucide-svelte/icons/trash';
import Trash2 from 'lucide-svelte/icons/trash-2';
import UserPlus from 'lucide-svelte/icons/user-plus';
// lucide renamed x-octagon → octagon-x; keep the caller-facing key below.
import XOctagon from 'lucide-svelte/icons/octagon-x';

// Keyed by the kebab-case name callers pass via `iconLeft` / `iconRight`.
export const iconRegistry: Record<string, ComponentType> = {
  archive: Archive,
  bookmark: Bookmark,
  check: Check,
  'chevron-up': ChevronUp,
  'circle-help': CircleHelp,
  code: Code,
  diff: Diff,
  download: Download,
  'external-link': ExternalLink,
  play: Play,
  plus: Plus,
  'rotate-ccw': RotateCcw,
  'scroll-text': ScrollText,
  search: Search,
  'settings-2': Settings2,
  'shield-check': ShieldCheck,
  'square-terminal': SquareTerminal,
  'terminal-square': SquareTerminal,
  trash: Trash,
  'trash-2': Trash2,
  'user-plus': UserPlus,
  'x-octagon': XOctagon,
};
