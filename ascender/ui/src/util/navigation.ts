function locationReplace(url: string): void {
  window.location.replace(url);
}

/**
 * True when handing `url` to `window.location` would fetch a page rather
 * than run it. A `javascript:` or `data:` URL resolves and "navigates" but
 * executes in the visitor's browser instead; only http and https (which a
 * relative path inherits from this page) are fit for a redirect.
 */
export function isHttpUrl(url: string): boolean {
  try {
    const { protocol } = new URL(url, window.location.origin);
    return protocol === 'http:' || protocol === 'https:';
  } catch {
    return false;
  }
}

/**
 * `path` as a path inside this app. A path that starts with more than one
 * slash, a backslash, or whitespace/control characters (`//host/x`,
 * `/\host/x`) is what a browser reads as a link to another host, and React
 * Router (8.4+) throws "External navigation is not allowed" when handed one,
 * blanking the app. Such a path can arrive from the address bar
 * (`#//host/x`) or from the redirect saved across an SSO round trip, so the
 * leading run is collapsed to a single slash: `//host/x` becomes `/host/x`,
 * an in-app path the router answers with its own not-found page.
 */
export function toInAppPath(path: string): string {
  // eslint-disable-next-line no-control-regex
  return `/${path.replace(/^[\u0000-\u0020/\\]+/, '')}`;
}

export default locationReplace;
