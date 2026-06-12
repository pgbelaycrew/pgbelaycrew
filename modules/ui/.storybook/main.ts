// SPDX-License-Identifier: AGPL-3.0-or-later
// Minimal Storybook config — install dependencies before running:
//   npm i -D @storybook/sveltekit @storybook/addon-essentials @storybook/addon-a11y storybook
import type { StorybookConfig } from '@storybook/sveltekit';

const config: StorybookConfig = {
  stories: ['../src/lib/components/**/*.stories.@(ts|svelte)'],
  addons: ['@storybook/addon-essentials', '@storybook/addon-a11y'],
  framework: { name: '@storybook/sveltekit', options: {} },
  staticDirs: ['../static'],
};
export default config;
