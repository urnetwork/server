# The worker's image: Dockerfile.base's programs with the local stack's Redis and MinIO. This stage needs no network
# once the three images it names are on the host.
FROM redis@sha256:becdda6c7f4b3fb42e42fd7f120bbf5c54c4caaaf16f26da24e4563d2c1f0576 AS redis
RUN mkdir -p /out/lib && cp /usr/local/bin/redis-server /out/ && cp -L /lib/ld-musl-aarch64.so.1 /out/ld.so && \
    ldd /usr/local/bin/redis-server | awk '$3 ~ /^\// {print $3}' | xargs -I{} cp -L {} /out/lib/
FROM cgr.dev/chainguard/minio@sha256:aea6c163749e1caca37f907976dcf337177ddf5f558808f2aa591618fd3a6eef AS minio
FROM sidecar-test-e2e-worker:1
COPY --from=redis /out /opt/redis
COPY --from=minio /usr/bin/minio /opt/minio
COPY entry.sh /entry.sh
RUN chmod 755 /entry.sh && mkdir -p /work /data
ENTRYPOINT ["/entry.sh"]
