"""Keeps an informer of ConfigMaps and takes part in an election. See common/probe-smoke.sh for what it answers."""
import logging
import os
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from kubernetes import client, config
from kubernetes.informer import SharedInformer
from kubernetes.leaderelection import electionconfig, leaderelection
from kubernetes.leaderelection.resourcelock.leaselock import LeaseLock

logging.basicConfig(level=logging.INFO)
config.load_incluster_config()
namespace = os.environ["NAMESPACE"]
core = client.CoreV1Api()
informer = SharedInformer(core.list_namespaced_config_map, namespace=namespace, label_selector="probe=yes")
informer.start()
leading = threading.Event()


def elect():
    while True:
        try:
            lock = LeaseLock("probe", namespace, os.environ["POD"])
            leaderelection.LeaderElection(electionconfig.Config(lock, 15, 10, 2, leading.set, leading.clear)).run()
        except Exception:  # such as a refused connection, which the library does not catch
            logging.exception("the election ended")
        leading.clear()
        time.sleep(2)


class Handler(BaseHTTPRequestHandler):
    def answer(self, code, text=""):
        self.send_response(code)
        self.end_headers()
        self.wfile.write(text.encode())

    def do_GET(self):
        if self.path == "/ping":
            # There is no public way to ask whether the first list came.
            self.answer(200 if informer.cache.list() else 503)
        elif self.path == "/store":
            self.answer(200, "".join(f"{o.metadata.name}={o.data['value']}\n" for o in informer.cache.list()))
        elif self.path == "/leader":
            self.answer(200, "yes" if leading.is_set() else "no")
        else:
            self.answer(404)

    def do_POST(self):
        value = self.rfile.read(int(self.headers["Content-Length"])).decode()
        core.create_namespaced_config_map(namespace, client.V1ConfigMap(
            metadata=client.V1ObjectMeta(name="value", labels={"probe": "yes"}), data={"value": value}))
        self.answer(200)


threading.Thread(target=elect, daemon=True).start()
ThreadingHTTPServer(("", 8080), Handler).serve_forever()
