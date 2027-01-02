import com.sun.net.httpserver.HttpServer;
import io.kubernetes.client.extended.leaderelection.LeaderElectionConfig;
import io.kubernetes.client.extended.leaderelection.LeaderElector;
import io.kubernetes.client.extended.leaderelection.resourcelock.LeaseLock;
import io.kubernetes.client.informer.SharedIndexInformer;
import io.kubernetes.client.informer.SharedInformerFactory;
import io.kubernetes.client.openapi.ApiClient;
import io.kubernetes.client.openapi.apis.CoreV1Api;
import io.kubernetes.client.openapi.models.V1ConfigMap;
import io.kubernetes.client.openapi.models.V1ConfigMapList;
import io.kubernetes.client.openapi.models.V1ObjectMeta;
import io.kubernetes.client.util.CallGeneratorParams;
import io.kubernetes.client.util.Config;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.stream.Collectors;

/** Keeps an informer of ConfigMaps and takes part in an election. See common/probe-smoke.sh for what it answers. */
public class Probe {
  static volatile boolean leading;

  public static void main(String[] args) throws Exception {
    String namespace = System.getenv("NAMESPACE");
    ApiClient client = Config.defaultClient();
    CoreV1Api core = new CoreV1Api(client);
    // A watch is quiet for longer than the client waits for an answer.
    ApiClient patient = Config.defaultClient();
    patient.setReadTimeout(0);
    CoreV1Api watching = new CoreV1Api(patient);
    SharedInformerFactory factory = new SharedInformerFactory(patient);
    SharedIndexInformer<V1ConfigMap> informer =
        factory.sharedIndexInformerFor(
            (CallGeneratorParams p) ->
                watching.listNamespacedConfigMap(namespace).labelSelector("probe=yes")
                    .resourceVersion(p.resourceVersion).watch(p.watch).timeoutSeconds(p.timeoutSeconds).buildCall(null),
            V1ConfigMap.class, V1ConfigMapList.class);
    factory.startAllRegisteredInformers();

    Thread election = new Thread(() -> {
      while (true) {
        LeaseLock lock = new LeaseLock(namespace, "probe", System.getenv("POD"), client);
        try (LeaderElector elector = new LeaderElector(
            new LeaderElectionConfig(lock, Duration.ofSeconds(15), Duration.ofSeconds(10), Duration.ofSeconds(2)))) {
          elector.run(() -> leading = true, () -> leading = false);
        } catch (RuntimeException e) {
          e.printStackTrace();
        }
        leading = false;
      }
    });
    election.setDaemon(true);
    election.start();

    HttpServer server = HttpServer.create(new InetSocketAddress(8080), 0);
    server.setExecutor(Executors.newCachedThreadPool());
    server.createContext("/", exchange -> {
      int code = 200;
      String text = "";
      switch (exchange.getRequestURI().getPath()) {
        case "/ping" -> code = informer.hasSynced() ? 200 : 503;
        case "/store" -> text = informer.getIndexer().list().stream()
            .map(m -> m.getMetadata().getName() + "=" + m.getData().get("value") + "\n").collect(Collectors.joining());
        case "/leader" -> text = leading ? "yes" : "no";
        case "/write" -> {
          String value = new String(exchange.getRequestBody().readAllBytes(), StandardCharsets.UTF_8);
          try {
            core.createNamespacedConfigMap(namespace, new V1ConfigMap()
                .metadata(new V1ObjectMeta().name("value").labels(Map.of("probe", "yes"))).data(Map.of("value", value))).execute();
          } catch (Exception e) {
            code = 500;
            text = e.toString();
          }
        }
        default -> code = 404;
      }
      byte[] body = text.getBytes(StandardCharsets.UTF_8);
      exchange.sendResponseHeaders(code, body.length == 0 ? -1 : body.length);
      exchange.getResponseBody().write(body);
      exchange.close();
    });
    server.start();
  }
}
