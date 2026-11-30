Grasshopper 2.16.1

One agent or app sending many requests at once no longer keeps the server
from answering your other agents.

- Each connection can have up to eight requests running at once. Every agent
  on a machine shares that machine's connection, so the limit covers all of
  them together. Extra requests wait up to six seconds for a turn, then are
  asked to retry a second later.
- Reading memory no longer waits behind another agent's saves: the server
  reads through its own connections while saves go through one at a time.
- When the server asks it to retry, the client waits and sends the request
  once more, then reports "busy, retry shortly" instead of "unavailable".
- Connecting and the connection check no longer wait behind a busy server.
  Disconnecting an app or turning off its review still applies to its next
  request. Signing in to the memory view is never held back.
