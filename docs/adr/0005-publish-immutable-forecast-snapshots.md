# Publish immutable forecast snapshots

Publish and verify each immutable payload before updating the latest manifest. Publication failure leaves the prior snapshot available, and late files cannot move the latest forecast reference time backward; verified corrections at the same reference time receive a new snapshot. Keep serving the last good snapshot during provider outages and report freshness separately from service readiness, so clients can still retrieve stale forecasts and decide whether they cover a trip.

Keep the payload referenced by the latest manifest even after its validity ends. After replacing the manifest, retain superseded payloads for a bounded grace period that covers manifest caching and in-flight retries.
