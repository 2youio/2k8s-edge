## ADDED Requirements

### Requirement: Edges dial the core, never the reverse
An edge node SHALL reach the core only through one tunnel it opens itself, to the cluster NLB's
2k8s-hub listener, as WebSocket over TLS. No core component SHALL open a connection to an edge
node's address. An edge behind NAT, or behind a firewall that allows only outbound TCP to that
listener, or only through an HTTP proxy named by `HTTPS_PROXY`, SHALL connect.

#### Scenario: Edge behind NAT
- **WHEN** an edge node with a private address behind NAT starts `2k8s-kube-api`
- **THEN** its tunnel is up within 10 s, and every 2k8s-hub knows which hub holds it

#### Scenario: Through an HTTP proxy
- **WHEN** the edge can reach the NLB only through an HTTP proxy set in `HTTPS_PROXY`
- **THEN** the tunnel is up through the proxy

#### Scenario: No inbound rule
- **WHEN** the edge firewall drops every inbound connection except established ones
- **THEN** the tunnel and every stream of it work

### Requirement: The tunnel is authenticated as the node
2k8s-hub SHALL accept a tunnel only with a client certificate of the cluster CA whose subject is
`system:node:<name>` in group `system:nodes`, or with a bootstrap token that a TokenReview
accepts. A tunnel opened with a bootstrap token SHALL be limited to streams to the apiserver and
SHALL NOT be reachable by name from the core.

#### Scenario: Valid node certificate
- **WHEN** an edge opens a tunnel with the kubelet client certificate of node `edge-0001`
- **THEN** the tunnel is accepted as `edge-0001`

#### Scenario: Expired or foreign certificate
- **WHEN** an edge presents an expired certificate, or one of another CA
- **THEN** the TLS handshake fails and no stream is opened

#### Scenario: Bootstrap token
- **WHEN** a new edge opens a tunnel with a valid bootstrap token
- **THEN** it can reach the apiserver, and no hub routes streams to it by node name

### Requirement: The hub forwards bytes to the apiserver only
An edge→core stream SHALL reach only the kube-apiserver. 2k8s-hub SHALL copy its bytes without
terminating the TLS inside, so the apiserver authenticates and authorizes the edge client's own
credentials. 2k8s-hub's ServiceAccount SHALL hold no rights beyond `tokenreviews create`, reading
EndpointSlices in `2k8s-edge`, `nodes get` and `nodes list` and patching `nodes/status` for
`EdgeConnected`, and those later stages add by name.

#### Scenario: kubectl through the tunnel
- **WHEN** a client on an edge runs `kubectl --server https://127.0.0.1:10550 get nodes` with a token of a ServiceAccount allowed to list nodes
- **THEN** it gets the node list, and the apiserver's audit log shows that ServiceAccount, not 2k8s-hub

#### Scenario: Other target
- **WHEN** a stream asks for any target other than the apiserver
- **THEN** 2k8s-hub closes it and counts it as refused

### Requirement: Every hub is active and no hub is a single point of failure
2k8s-hub SHALL run on every core node, all active, with no leader. The tunnel registry SHALL be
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
- **THEN** every edge has a tunnel again within 2 minutes, through the other two

#### Scenario: Two claims
- **WHEN** an edge reconnects to hub B before hub A has noticed its old tunnel is dead
- **THEN** within 10 s every hub routes to B, and A has closed the old tunnel

#### Scenario: No API writes for the registry
- **WHEN** 1000 edges connect, and then a hub restarts
- **THEN** 2k8s-hub writes no object for the registry, and writes `EdgeConnected` only for nodes whose state changed for more than 30 s

### Requirement: Rolling upgrades hand tunnels over gradually
A 2k8s-hub that is asked to stop SHALL fail its NLB health check at once, and SHALL close its
tunnels spread evenly over 60 s. A rolling upgrade of the DaemonSet SHALL leave every edge with a
tunnel at the end, and no edge without one for more than 60 s at a time.

#### Scenario: Rolling upgrade
- **WHEN** the 2k8s-hub DaemonSet is upgraded one core node at a time with 1000 edges connected
- **THEN** no edge is without a tunnel for more than 60 s at a time, and the apiserver's request rate from edges stays under twice its steady rate

### Requirement: Capacity of 10 000 edges
With three core nodes, 2k8s-hub SHALL hold tunnels of 10 000 edges, and of 10 000 with one core
node down, with each hub under 1 GiB of memory and one CPU core at steady state.

#### Scenario: Load test
- **WHEN** 10 000 simulated edges hold tunnels and each opens one stream a minute
- **THEN** every stream succeeds, and each hub stays within the budget

### Requirement: Tunnel state is observable
2k8s-hub SHALL export per hub the tunnels it holds, connects and disconnects by reason, open
streams, bytes each way and peer forwards, and per node whether its tunnel is up. An alert SHALL
fire when an edge node that had a tunnel has had none for 10 minutes, and when hubs disagree on a
node's holder for more than a minute.

#### Scenario: Edge down
- **WHEN** an edge node's tunnel is down for 10 minutes
- **THEN** the alert names the node, and clears when the tunnel is back

### Requirement: Edge nodes carry their connection state
2k8s-hub SHALL set the Node condition `EdgeConnected` of each edge node. It SHALL be `True` while
the node's tunnel is up. While the tunnel is down it SHALL be `False`, with reason `Autonomous`.
If the node's autonomy has a limit, it SHALL name the time left, and the reason SHALL become
`AutonomyExpired` when that runs out. A change SHALL be written
only after it has held for 30 s. 2k8s-hub SHALL NOT renew an edge node's Lease or set its Ready
condition.

#### Scenario: Tunnel lost
- **WHEN** an edge node's tunnel has been down for 1 minute
- **THEN** its Node shows `EdgeConnected=False`, reason `Autonomous`, and the kubelet's Lease expires as usual

#### Scenario: Hub restart
- **WHEN** a hub restarts and its edges reconnect to other hubs within 30 s
- **THEN** no `EdgeConnected` condition is rewritten
