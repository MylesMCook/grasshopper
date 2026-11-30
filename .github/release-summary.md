Grasshopper 2.16.1

One agent or app sending many requests at once no longer keeps the server
from answering your other agents.

- Each connection can have up to four requests running at once. Extra ones
  wait briefly, then are asked to retry a second later. Agents that send one
  request at a time are unaffected.
- Connecting and the connection check no longer wait behind a busy server.
  Disconnecting an app or turning off its review still applies to its next
  request.
