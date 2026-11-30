Grasshopper 2.15.0

Handoffs are per project, and memory you saved after reading outside content
says so.

- Each project keeps its own latest handoff, capped at 600 characters. The
  shared memory policy agents follow is shorter and stricter about what to
  save; it is built into the client, so every agent gets it with this update.
- A memory saved after an agent used web search, fetch or another MCP server is
  marked in the memory view, so you can check it before keeping it. Grasshopper
  for Pi sets this on its own.
- Kept decisions and lessons come back for review after 180 days, so old ones
  can be confirmed or archived.
- `--allowed-proxy-host` takes a comma-separated list, so a server can move to
  a new private address without cutting off clients still on the old one.
