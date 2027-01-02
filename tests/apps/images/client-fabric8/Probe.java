import com.sun.net.httpserver.HttpServer;
import io.fabric8.kubernetes.api.model.ConfigMap;
import io.fabric8.kubernetes.api.model.ConfigMapBuilder;
import io.fabric8.kubernetes.client.KubernetesClient;
import io.fabric8.kubernetes.client.KubernetesClientBuilder;
import io.fabric8.kubernetes.client.extended.leaderelection.LeaderCallbacks;
import io.fabric8.kubernetes.client.extended.leaderelection.LeaderElectionConfigBuilder;
import io.fabric8.kubernetes.client.extended.leaderelection.resourcelock.LeaseLock;
import io.fabric8.kubernetes.client.informers.SharedIndexInformer;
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
    KubernetesClient client = new KubernetesClientBuilder().build();
    SharedIndexInformer<ConfigMap> informer = client.configMaps().inNamespace(namespace).withLabel("probe", "yes").runnableInformer(0);
    informer.exceptionHandler((started, e) -> true); // goes on, also if the first list fails
    informer.start();

    Thread election = new Thread(() -> {
      while (true) {
        try {
          client.leaderElector().withConfig(new LeaderElectionConfigBuilder()
              .withName("probe").withLock(new LeaseLock(namespace, "probe", System.getenv("POD")))
              .withLeaseDuration(Duration.ofSeconds(15)).withRenewDeadline(Duration.ofSeconds(10)).withRetryPeriod(Duration.ofSeconds(2))
              .withLeaderCallbacks(new LeaderCallbacks(() -> leading = true, () -> leading = false, leader -> {})).build()).build().run();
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
        case "/store" -> text = informer.getStore().list().stream()
            .map(m -> m.getMetadata().getName() + "=" + m.getData().get("value") + "\n").collect(Collectors.joining());
        case "/leader" -> text = leading ? "yes" : "no";
        case "/write" -> {
          String value = new String(exchange.getRequestBody().readAllBytes(), StandardCharsets.UTF_8);
          try {
            client.configMaps().inNamespace(namespace).resource(new ConfigMapBuilder().withNewMetadata()
                .withName("value").withLabels(Map.of("probe", "yes")).endMetadata().withData(Map.of("value", value)).build()).create();
          } catch (RuntimeException e) {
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
