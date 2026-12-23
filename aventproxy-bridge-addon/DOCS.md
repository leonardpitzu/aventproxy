# Philips Avent WebRTC Bridge

Serves the video of your Philips Avent baby monitors over RTSP, for the
Philips Avent integration's camera entities.

## Setup

1. Install this app and start it.
2. Add the **Philips Avent Baby Monitor** integration under
   **Settings > Devices & services**.

There is nothing to fill in on the **Configuration** tab. The integration sets
this app's options itself, through the Supervisor: the account session, each
camera's local key and password, the RTSP port and who may open it. It restarts
the app when they change, and only then. Anything edited on that tab by hand is
overwritten the next time the integration starts.

The stream has no password, so only this machine can open it. If a recorder or
player elsewhere needs it, turn on **Let other devices open the stream** in the
integration's options.

Every stream is taken from the monitor over the local network. Only if that
fails does the app go through the Tuya cloud, for that stream alone.

With **Two-way audio** on in the integration's options, a client can talk through
the monitor. Its speaker is open only while somebody talks, over the local
network first as well.

Until the integration has set the options, the app logs that it is waiting and
serves nothing.

Removing the integration stops the app and clears its options.
