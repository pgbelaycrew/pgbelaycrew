// SPDX-License-Identifier: AGPL-3.0-or-later
import type { StorageProvider } from '$lib/domain';

/**
 * Where the bucket-usage figure comes from, per provider. Each entry names
 * the actual API call we'll use when this mock is replaced by the real
 * controller — keeping the labels here means the UI never has to guess.
 *
 * - `service` is the human-readable service name shown in tooltips.
 * - `api` is the operation that returns the metric (cite-able in audit).
 * - `metric` is the specific datum we read from the response.
 * - `cadence` is the publication frequency the provider commits to.
 */
export interface UsageSource {
  provider: StorageProvider;
  service: string;
  api: string;
  metric: string;
  cadence: 'daily' | 'hourly' | 'realtime';
}
