import { render } from '@solidjs/web';
// JetBrains Mono ships with the app (no third-party font origin, so the hub's CSP stays
// 'self' and the font works offline and in the desktop app).
import '@fontsource/jetbrains-mono/300.css';
import '@fontsource/jetbrains-mono/400.css';
import '@fontsource/jetbrains-mono/400-italic.css';
import '@fontsource/jetbrains-mono/500.css';
import '@fontsource/jetbrains-mono/600.css';
import App from './App';
import './styles.css';

const root = document.getElementById('root');
if (!root) {
  throw new Error('Missing #root mount element');
}

render(() => <App />, root);
