# 2k8s-edge/hub-tunnel Specification

## Purpose

The tunnel that an edge node opens to the core: who may open it, what may pass, and how the hubs share the
tunnels among them.

## Requirements

### Requirement: Edges dial the core, never the reverse
An edge node SHALL reach the core only through one tunnel it opens itself, to the port of the
hubs or a TCP load balancer in front of it, as WebSocket over TLS. No core component SHALL open a connection to an edge
node's address. An edge behind NAT, or behind a firewall that allows only outbound TCP to that
listener, or only through an HTTP proxy named by `HTTPS_PROXY`, SHALL connect.

#### Scenario: Edge behind NAT
- **WHEN** an edge node with a private address behind NAT starts `2k8s-kube-api`
- **THEN** its tunnel is up within 10 s, and every 2k8s-hub knows which hub holds it

#### Scenario: Through an HTTP proxy
- **WHEN** the edge can reach the hubs only through an HTTP proxy set in `HTTPS_PROXY`
- **THEN** the tunnel is up through the proxy

#### Scenario: No inbound rule
- **WHEN** the edge firewall drops every inbound connection except established ones
- **THEN** the tunnel and every stream of it work

### Requirement: Bulk transfers do not break the tunnel
On a slow link the tunnel's keepalive waits behind the data of other streams. Each side SHALL give it 60 s, and SHALL
end a tunnel whose other side does not answer, within 90 s.

#### Scenario: Transfers fill a slow link
- **WHEN** four transfers go up through the tunnel on a link of 256 kbit/s
- **THEN** the tunnel stays up

#### Scenario: Link gone without a word
- **WHEN** the link drops every packet
- **THEN** the edge node takes its tunnel for down within 90 s

### Requirement: The tunnel is authenticated as the node
2k8s-hub SHALL accept a tunnel only with a client certificate of the cluster's client CA whose subject is
`system:node:<name>` in group `system:nodes`, or with a bootstrap token of group
`system:bootstrappers:2k8s-edge` that a TokenReview accepts. A tunnel opened with a bootstrap token SHALL be
limited to streams to the apiserver, SHALL NOT be reachable by name from the core and SHALL end after 10 minutes.

#### Scenario: Valid node certificate
- **WHEN** an edge opens a tunnel with the kubelet client certificate of node `edge-0001`
- **THEN** the tunnel is accepted as `edge-0001`

#### Scenario: Expired or foreign certificate
- **WHEN** an edge presents an expired certificate, or one of another CA
- **THEN** the TLS handshake fails and no stream is opened

#### Scenario: Bootstrap token
- **WHEN** a new edge opens a tunnel with a valid bootstrap token
- **THEN** it can reach the apiserver, and no hub routes streams to it by node name

#### Scenario: Token of another kind
- **WHEN** a client opens a tunnel with a ServiceAccount token, or a bootstrap token of another group
- **THEN** it is refused with `401`

### Requirement: The hub forwards bytes to the apiserver only
An edge→core stream SHALL reach only the kube-apiserver. 2k8s-hub SHALL copy its bytes without
terminating the TLS inside, so the apiserver authenticates and authorizes the edge client's own
credentials. 2k8s-hub's ServiceAccount SHALL hold only the rights that its own calls need, and none to act for an
edge or its pods.

#### Scenario: kubectl through the tunnel
- **WHEN** a client on an edge asks the apiserver who it is, with the token of a ServiceAccount
- **THEN** the answer is that ServiceAccount, not 2k8s-hub

#### Scenario: Other target
- **WHEN** a stream asks for any target other than the apiserver
- **THEN** 2k8s-hub closes it and counts it as refused

### Requirement: Every hub is active and no hub is a single point of failure
2k8s-hub SHALL run on every control plane node, all active, with no leader. The tunnel registry SHALL be
kept among the hubs, not in the API: no object SHALL be written per tunnel or per connect. A
stream from any hub to a node SHALL reach that node through the hub holding its tunnel. When a
hub stops, its edges SHALL reconnect to the others with a jittered backoff of at most 30 s between
tries, and every other edge SHALL keep its tunnel.

#### Scenario: Hub crashes
- **WHEN** the 2k8s-hub holding `edge-0001`'s tunnel is killed
- **THEN** `edge-0001` reconnects to another hub within 40 s, and the edges held by the other hubs see no disconnect

#### Scenario: Stream through a peer
- **WHEN** a 2k8s-hub that does not hold `edge-0001`'s tunnel opens a stream to it
- **THEN** the stream is forwarded to the holder and reaches `edge-0001`

#### Scenario: Core node lost
- **WHEN** one of three core nodes is stopped
- **THEN** every edge has a tunnel again within 3 minutes, through the other two

#### Scenario: Two claims
- **WHEN** an edge reconnects to hub B before hub A has noticed its old tunnel is dead
- **THEN** within 10 s every hub routes to B, and A has closed the old tunnel

#### Scenario: No API writes for the registry
- **WHEN** edges connect, and then a hub restarts
- **THEN** 2k8s-hub writes no object for the registry, and writes `EdgeConnected` only for nodes whose state changed for more than 30 s

### Requirement: Rolling upgrades hand tunnels over gradually
A 2k8s-hub that is asked to stop SHALL fail its readiness check at once, and SHALL close its
tunnels spread evenly over 60 s. A rolling upgrade of the DaemonSet SHALL leave every edge with a
tunnel at the end, and no edge without one for more than 60 s at a time.

#### Scenario: Rolling upgrade
- **WHEN** the 2k8s-hub DaemonSet is upgraded one node at a time
- **THEN** no edge is without a tunnel for more than 60 s at a time

### Requirement: Tunnel state is observable
2k8s-hub SHALL export per hub the tunnels it holds, connects and disconnects by reason, open
streams, bytes each way and peer forwards, how many nodes more than one hub claims, and per node whether its tunnel
is up. A node that had a tunnel and has none SHALL be reported as down by exactly one hub, so that an alert can be
made of it.

#### Scenario: Edge down
- **WHEN** an edge node's tunnel is down
- **THEN** `edge_hub_node_tunnel_up` is 0 for the node, and 1 when the tunnel is back

### Requirement: Edge nodes carry their connection state
2k8s-hub SHALL set the Node condition `EdgeConnected` of each edge node. It SHALL be `True` while
the node's tunnel is up. While the tunnel is down it SHALL be `False`, with reason `Autonomous`.
If the node's autonomy has a limit, it SHALL name the time left, and the reason SHALL become
`AutonomyExpired` when that runs out. A change SHALL be written
only after it has held for 30 s. A node without a tunnel that is no 2k8s-edge node, such as one that has
gone back to KubeEdge, SHALL NOT have the condition. 2k8s-hub SHALL NOT renew an edge node's Lease or set its Ready
condition.

#### Scenario: Tunnel lost
- **WHEN** an edge node's tunnel has been down for 1 minute
- **THEN** its Node shows `EdgeConnected=False`, reason `Autonomous`, and the kubelet's Lease expires as usual

#### Scenario: Back to KubeEdge
- **WHEN** KubeEdge has run a converted node again for 1 minute
- **THEN** its Node has no condition `EdgeConnected`, and `edge_hub_node_tunnel_up` does not report it as down;
  a hub that takes over within 10 minutes may, until it has read the Nodes again

#### Scenario: Hub restart
- **WHEN** a hub restarts and its edges reconnect to other hubs within 30 s
- **THEN** no `EdgeConnected` condition is rewritten
