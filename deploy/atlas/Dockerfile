FROM arigaio/atlas:1.4.6@sha256:cf798820ef5a34f0a8d2166a76ce8d6abba676086d39026e9e370c89739e205e AS upstream

FROM alpine:3.23.3@sha256:25109184c71bdad752c8312a8623239686a9a2071e8825f20acb8f2198c3f659
RUN apk add --no-cache ca-certificates \
    && if [ "$(apk --print-arch)" = x86_64 ]; then apk add --no-cache qemu-x86_64; fi
COPY --from=upstream /atlas /usr/local/bin/atlas
COPY entrypoint.sh /usr/local/bin/atlas-entrypoint
RUN chmod 0555 /usr/local/bin/atlas /usr/local/bin/atlas-entrypoint
ENTRYPOINT ["/usr/local/bin/atlas-entrypoint"]
