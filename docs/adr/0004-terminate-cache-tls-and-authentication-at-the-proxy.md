# Terminate cache TLS and authentication at the proxy

Clients require HTTPS for self-hosted cache URLs, including connection tests and forecast downloads. A reverse proxy can terminate TLS and enforce optional Basic Auth on the cache API, leaving RainVector to serve HTTP on a private upstream without managing user accounts. Clients accept only relative object references that stay under the configured cache origin and path, scope Basic credentials to that same base, and do not follow cache redirects.
