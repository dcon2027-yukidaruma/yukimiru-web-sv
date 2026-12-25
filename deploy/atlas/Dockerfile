FROM arigaio/atlas:1.4.8@sha256:3771cdd102eb6b32bad475e95ec95fdf0bd3840a1a5a1971232d7a1895d691ec AS upstream

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache ca-certificates \
    && if [ "$(apk --print-arch)" = x86_64 ]; then apk add --no-cache qemu-x86_64; fi
COPY --from=upstream /atlas /usr/local/bin/atlas
COPY entrypoint.sh /usr/local/bin/atlas-entrypoint
RUN chmod 0555 /usr/local/bin/atlas /usr/local/bin/atlas-entrypoint
ENTRYPOINT ["/usr/local/bin/atlas-entrypoint"]
