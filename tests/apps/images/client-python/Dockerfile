# The Python client with its tests, and a program with an informer and an election.
FROM docker.io/library/python:3.14-slim-trixie@sha256:6d1ef73b35eb9aa9e2e268517bc82e2e8ec7a74dbac397b46c70b020331084d0
WORKDIR /src
RUN apt-get update -qq && apt-get install -qqy --no-install-recommends openssl ca-certificates && rm -rf /var/lib/apt/lists
ARG REPO COMMIT
ADD ${REPO}.git#${COMMIT} .
RUN pip install --no-cache-dir -q . pytest -r requirements-asyncio.txt -r test-requirements-asyncio.txt
COPY probe.py /
CMD ["python", "-u", "/probe.py"]
