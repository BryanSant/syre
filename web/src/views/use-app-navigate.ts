import { useInRouter, useNavigate } from '@solidjs/router';

/**
 * Navigates to an app path: through the router when the component is inside one, else by
 * pushing the history entry and announcing it (tests and views mounted on their own).
 */
export function useAppNavigate(): (path: string) => void {
  const routerNavigate = useInRouter() ? useNavigate() : null;
  return (path: string) => {
    if (routerNavigate) {
      routerNavigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };
}
