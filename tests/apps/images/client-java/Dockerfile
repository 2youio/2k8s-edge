# The Java client of Kubernetes with its tests, and a program with an informer and an election.
FROM docker.io/library/maven:3.9-eclipse-temurin-21@sha256:99e61abcff91a9b1333463bd8451fb18495d6eba9250ac66a338b518f8278320
ARG REPO COMMIT VERSION
WORKDIR /src
# Not with ADD: it wants the submodules, and one has no address.
RUN git init -q && git fetch -q --depth 1 "$REPO" "$COMMIT" && git checkout -q FETCH_HEAD
RUN mvn -B -q install -pl e2e -am -Dmaven.test.skip=true && \
    cd e2e && mvn -B -q test -De2e.skip=false -Dtest=None -Dsurefire.failIfNoSpecifiedTests=false
WORKDIR /probe
COPY pom.xml ./
COPY Probe.java src/main/java/
RUN mvn -B -q package dependency:copy-dependencies -Dclient.version="${VERSION#v}"
CMD ["java", "-cp", "/probe/target/classes:/probe/target/dependency/*", "Probe"]
