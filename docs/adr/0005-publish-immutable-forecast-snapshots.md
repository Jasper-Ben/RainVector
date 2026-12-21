# Publish immutable forecast snapshots

Publish and verify each immutable payload before updating the latest manifest. Publication failure leaves the prior snapshot available, and late files cannot move the latest forecast reference time backward; verified corrections at the same reference time receive a new snapshot. Keep serving the last good snapshot during provider outages and report freshness separately from service readiness, so clients can still retrieve stale forecasts and decide whether they cover a trip.

Keep the payload referenced by the latest manifest even after its validity ends. After replacing the manifest, retain superseded payloads for a bounded grace period that covers manifest caching and in-flight retries.

## Direct-access retention

Direct access retains only the last good normalized forecast snapshot for its weather source, in the same format as cached forecasts. The direct client and cache publisher use the same provider pairing and normalization at refresh. Offline evaluation uses one snapshot reader and does not reopen the raw HDF5 pair. Sharing the format does not require the direct client to use the cache protocol or contact a cache endpoint. [#9](https://github.com/Jasper-Ben/RainVector/issues/9) defines the v1 encoding and decode limits based on real files and representative Android measurements.

Verify and report a snapshot digest covering the stored data, domain mask and metadata used for evaluation. Separately retain both KNMI dataset names and versions, file identifiers, provider revision records and source content hashes, plus the normalization version, as forecast provenance. The source hashes identify the original files but cannot recover their bytes. Fixing normalization or mask derivation requires re-ingesting the source pair into a new snapshot; it does not change an installed snapshot.

A failed refresh leaves the previous snapshot and its original domain mask intact for that weather source. Staleness neither moves that mask to another snapshot nor extends forecast validity. Until the v1 cutover, the CLI retains the raw pair. At the [#26](https://github.com/Jasper-Ben/RainVector/issues/26) cutover, pre-release direct-access caches are not migrated or read; users run one explicit `rainvector refresh` after upgrading.
