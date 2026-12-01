import { Component, type ErrorInfo, type ReactNode } from 'react';

// Top-level render-error boundary. Without one, a thrown render error unmounts
// the whole React tree and the user sees a BLANK page with no clue why. This
// shows a readable fallback instead, and logs the error through console.error
// so the Moses browser logger (moses-browser-logger) reports it.
//
// Canonical copy: shared/error-boundary/ in the templates repo; every frontend
// template vendors it byte-for-byte (tools/check-vendored-error-boundary.sh).
// Mount it OUTSIDE every provider in main.tsx so a provider crash is caught too.
// Error boundaries only catch render/lifecycle errors, not event handlers or
// async code: handle those where they happen (query `error` state, try/catch).

interface Props {
  children: ReactNode;
}

interface State {
  error: Error | null;
}

export default class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null };

  static getDerivedStateFromError(error: unknown): State {
    return { error: error instanceof Error ? error : new Error(String(error)) };
  }

  componentDidCatch(error: unknown, info: ErrorInfo): void {
    console.error('Render error caught by ErrorBoundary:', error, info.componentStack);
  }

  render(): ReactNode {
    const { error } = this.state;
    if (!error) return this.props.children;
    return (
      <div
        role="alert"
        style={{ maxWidth: '40rem', margin: '4rem auto', padding: '0 1rem', fontFamily: 'system-ui, sans-serif' }}
      >
        <h1 style={{ fontSize: '1.25rem' }}>Something went wrong</h1>
        <p>This page hit an unexpected error and could not be displayed.</p>
        <pre style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{error.message}</pre>
        <button type="button" onClick={() => window.location.reload()}>
          Reload
        </button>
      </div>
    );
  }
}
