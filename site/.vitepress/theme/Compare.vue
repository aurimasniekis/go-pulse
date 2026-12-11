<script setup lang="ts">
import { withBase } from 'vitepress';

// A static before/after pair: the screenshot from the previous release (public/screenshots/before-<version>/) beside the
// current one (public/screenshots/). `themed` pages follow the site theme, like Shot.
defineProps<{ name: string; before: string; alt: string; themed?: boolean; caption?: string }>();
</script>

<template>
  <figure class="pl-compare">
    <div class="pl-compare-grid">
      <div class="pl-compare-side">
        <div class="pl-compare-label">Before ({{ before }})</div>
        <template v-if="themed">
          <img class="pl-light" :src="withBase(`/screenshots/before-${before}/${name}-light.png`)" :alt="`${alt} (${before})`" loading="lazy" />
          <img class="pl-dark" :src="withBase(`/screenshots/before-${before}/${name}-dark.png`)" :alt="`${alt} (${before})`" loading="lazy" />
        </template>
        <img v-else :src="withBase(`/screenshots/before-${before}/${name}.png`)" :alt="`${alt} (${before})`" loading="lazy" />
      </div>
      <div class="pl-compare-side">
        <div class="pl-compare-label pl-compare-new">Now (0.2.0)</div>
        <template v-if="themed">
          <img class="pl-light" :src="withBase(`/screenshots/${name}-light.png`)" :alt="`${alt} (0.2.0)`" loading="lazy" />
          <img class="pl-dark" :src="withBase(`/screenshots/${name}-dark.png`)" :alt="`${alt} (0.2.0)`" loading="lazy" />
        </template>
        <img v-else :src="withBase(`/screenshots/${name}.png`)" :alt="`${alt} (0.2.0)`" loading="lazy" />
      </div>
    </div>
    <figcaption v-if="caption">{{ caption }}</figcaption>
  </figure>
</template>
