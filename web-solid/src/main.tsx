import { render } from '@solidjs/web';
import { registerSW } from 'virtual:pwa-register';
import { hostInfo } from './core/services/host';
import App from './App';
import './styles.css';

// Desktop WebViews (WKWebView / WebView2 / WebKitGTK) inject window.__syreHost and must
// never register a Service Worker. Browsers / mobile PWAs register it in production.
if (!import.meta.env.DEV && !hostInfo()) {
  registerSW({ immediate: false });
}

const root = document.getElementById('root');
if (!root) {
  throw new Error('Missing #root mount element');
}

render(() => <App />, root);
