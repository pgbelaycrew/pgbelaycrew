// SPDX-License-Identifier: AGPL-3.0-or-later
import '../src/app.css';

export const parameters = {
  backgrounds: { default: 'zerobyte', values: [{ name: 'zerobyte', value: '#0a0a0a' }] },
  controls: { matchers: { color: /(background|color)$/i, date: /Date$/ } },
};
