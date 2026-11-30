import { Routes } from '@angular/router';

/**
 * Dev-build routes. Production builds replace this file with dev-routes.prod.ts
 * (angular.json fileReplacements), so the gallery is not in the shipped bundle.
 */
export const DEV_ROUTES: Routes = [
  // Every agent output shape rendered by the real transcript (SYR-XBS8G).
  {
    path: 'dev/transcript',
    title: 'Transcript gallery · Syre',
    loadComponent: () => import('./transcript-gallery.component').then((m) => m.TranscriptGalleryComponent),
  },
];
