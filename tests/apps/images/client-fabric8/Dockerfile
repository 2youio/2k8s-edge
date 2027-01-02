# fabric8's Java client with its tests, and a program with an informer and an election.
FROM docker.io/library/maven:3.9-eclipse-temurin-21@sha256:99e61abcff91a9b1333463bd8451fb18495d6eba9250ac66a338b518f8278320
ARG REPO COMMIT VERSION
WORKDIR /src
ADD ${REPO}.git#${COMMIT} .
# The profile of its tests ignores skipTests, so this asks for a test that there is not.
RUN mvn -B -q install -Pitests -pl kubernetes-itests -am -Djacoco.skip=true -DskipITs -Dtest=None -Dsurefire.failIfNoSpecifiedTests=false
WORKDIR /probe
COPY pom.xml ./
COPY Probe.java src/main/java/
RUN mvn -B -q package dependency:copy-dependencies -Dclient.version="${VERSION#v}"
CMD ["java", "-cp", "/probe/target/classes:/probe/target/dependency/*", "Probe"]
