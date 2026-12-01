// The app is served from the apps origin, in a sandboxed iframe, with NO Moses
// session cookie and no Moses API: the browser may only talk to this app's own
// backend under its own base path, and may load nothing from other origins.
// These guards read the shipped sources, so a regression fails here.

import { describe, expect, it } from 'vitest';
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';

const root = join(import.meta.dirname, '..', '..');
const src = join(root, 'src');

function walk(dir: string, out: string[] = []): string[] {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) walk(p, out);
    else out.push(p);
  }
  return out;
}

function stripComments(code: string): string {
  return code.replace(/\/\*[\s\S]*?\*\//g, '').replace(/(^|[^:])\/\/[^\n]*/g, '$1');
}

const sources = walk(src).filter(
  (f) => /\.(ts|tsx)$/.test(f) && !/\.test\.(ts|tsx)$/.test(f) && !f.endsWith('.d.ts'),
);

describe('apps-origin contract', () => {
  it('has sources to check', () => {
    expect(sources.length).toBeGreaterThan(10);
  });

  it('never calls the Moses platform API from the browser', () => {
    const banned: [RegExp, string][] = [
      [/['"`]\/auth\//, "the Moses /auth routes (no session on the apps origin)"],
      [/['"`][^'"`]*\/api-keys/, 'the platform key API (a signed-in person mints keys in Moses)'],
      [/\/mcp\/keys/, 'the platform key API'],
      [/iframe-sdk/, 'the platform iframe SDK (the bot never invokes platform actions)'],
      [/lib\/platform/, 'the removed platform client'],
      [/VITE_PLATFORM_API_BASE/, 'a platform API base'],
    ];
    const hits: string[] = [];
    for (const f of sources) {
      const code = stripComments(readFileSync(f, 'utf8'));
      for (const [re, why] of banned) if (re.test(code)) hits.push(`${relative(src, f)}: ${why}`);
    }
    expect(hits).toEqual([]);
  });

  it('keeps no Moses cookie/CSRF machinery (the bot backend authenticates by gateway headers)', () => {
    const hits: string[] = [];
    for (const f of sources) {
      const code = stripComments(readFileSync(f, 'utf8'));
      if (/withCredentials|document\.cookie|X-CSRF|window\.top|window\.parent/.test(code)) {
        hits.push(relative(src, f));
      }
    }
    expect(hits).toEqual([]);
  });

  it('builds every request URL from the app base path, never root-relative', () => {
    const hits: string[] = [];
    for (const f of sources) {
      const code = stripComments(readFileSync(f, 'utf8'));
      if (/\b(fetch|axios\.(get|post|put|patch|delete))\(\s*['"`]\//.test(code)) hits.push(relative(src, f));
    }
    expect(hits).toEqual([]);
  });

  it('loads nothing from third-party origins', () => {
    const files = [join(root, 'index.html'), ...walk(src).filter((f) => f.endsWith('.css'))];
    const hits: string[] = [];
    for (const f of files) {
      const text = readFileSync(f, 'utf8').replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '');
      if (/(src|href)\s*=\s*["']https?:\/\//i.test(text) || /url\(\s*["']?https?:\/\//i.test(text) || /@import[^;]*https?:\/\//i.test(text)) {
        hits.push(relative(root, f));
      }
    }
    expect(hits).toEqual([]);
  });

  it('index.html does not load a platform script from the apps origin root', () => {
    const html = readFileSync(join(root, 'index.html'), 'utf8').replace(/<!--[\s\S]*?-->/g, '');
    expect(html).not.toMatch(/<script[^>]+src="\/api\//);
  });
});
