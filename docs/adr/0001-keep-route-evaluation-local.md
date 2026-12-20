# Keep route evaluation local

First-party clients evaluate existing routes and compare departure times on-device; RainVector does not calculate routes from a road network for the MVP. Weather services distribute fixed regional forecasts rather than accepting routes, locations, or travel plans, trading larger downloads for a privacy boundary that users need not trust a routing server to enforce. Route import and evaluation never trigger weather requests: users refresh the selected source separately and explicitly switch sources rather than falling back on failure.

Android keeps routes only when users explicitly save them and excludes saved routes from cloud backup. First-party cache deployments omit per-request access logs by default, relying on aggregate metrics and operational errors rather than retaining individual fetch histories; proxies and CDNs may still observe network metadata.
