package api

// A tenant's factory is a plain folder on the server that the tenant owns,
// holding what its pipelines' steps may ask for beyond fplus itself:
//
//	mcp.json                 MCP servers, in Claude Code's .mcp.json shape
//	images/<name>/Dockerfile images with the tools a step needs, built on
//	                         the agent image (ARG AGENT_IMAGE, FROM ${AGENT_IMAGE})
//
// Workers fetch it (GET /factory, a .tar.gz) when a step uses it, and know
// it by FactoryHash.
