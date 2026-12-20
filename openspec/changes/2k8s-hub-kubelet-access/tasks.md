# Tasks

## 1. Checks first

- [ ] 1.1 On a throwaway MicroK8s VM: kubelite honours `--egress-selector-config-file` with an HTTPConnect UDS proxy (`kubectl logs` of a core pod goes through a test proxy). If not, fall back to D4's DNAT scheme and revise this change
- [ ] 1.2 The apiserver's health check (`ke/apiserver-health`) fails when its cluster egress is down, or add that check
- [ ] 1.3 metrics-server's kubelet client honours `HTTPS_PROXY`, or pick another path for it

## 2. 2k8s-hub

- [ ] 2.1 CONNECT listener on a Unix socket; route by node name; direct dial for the rest
- [ ] 2.2 `kubelet` stream type; peer forwarding as for S1
- [ ] 2.3 Metrics by target class (edge tunnel, direct), refusals, open streams

## 3. 2k8s-kube-api

- [ ] 3.1 Splice `kubelet` streams to `127.0.0.1:10250`

## 4. Core installer

- [ ] 4.1 Egress selector file and `--kubelet-preferred-address-types` on each core node, one node at a time, apiserver healthy before the next
- [ ] 4.2 metrics-server for 2k8s-edge nodes

## 5. Live tests (`ke/tests`)

- [ ] 5.1 exec, logs -f, attach, port-forward (100 MiB, two connections), top, on a 2k8s-edge node behind NAT
- [ ] 5.2 The same commands on a KubeEdge node in the same cluster still work
- [ ] 5.3 A webhook call and `kubectl proxy` to a Service still work
