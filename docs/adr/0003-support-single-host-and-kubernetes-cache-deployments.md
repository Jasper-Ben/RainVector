# Support single-host and Kubernetes cache deployments

Support a Docker Compose setup with persistent local filesystem storage as well as a Helm setup with external S3-compatible storage. A private operator can run a cache on one host without provisioning a cluster or bucket. Both setups expose the same weather distribution protocol; neither is required to evaluate a route offline.
