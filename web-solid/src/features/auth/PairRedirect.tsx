import { useInRouter, useNavigate } from '@solidjs/router';
import { onSettled } from 'solid-js';
import { deepLinkFromSearch } from '../../core/routing/deep-link';

/**
 * The `/pair/:code` route for a browser that is already signed in: there is nothing to
 * pair, so open the app. (Signed out, the app shows the pairing page instead and this
 * route keeps the code in the address bar.)
 */
export function PairRedirect() {
  const inRouter = useInRouter();
  const navigate = inRouter ? useNavigate() : null;

  onSettled(() => {
    const next = typeof location === 'undefined' ? null : deepLinkFromSearch(location.search);
    const target = next ?? '/';
    queueMicrotask(() => {
      if (navigate) {
        navigate(target, { replace: true });
      } else if (typeof location !== 'undefined') {
        location.replace(target);
      }
    });
  });

  return null;
}

export default PairRedirect;
