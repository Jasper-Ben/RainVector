# Start with one Go module

Keep the Go core, provider adapters, CLI, server, and mobile bindings in one MIT-licensed module. This replaces the proposed split between separately versioned modules while keeping the calculation core independent of network, storage, server, and mobile packages. Version the public weather protocol separately so independently deployed clients and caches do not need to upgrade in lockstep.
