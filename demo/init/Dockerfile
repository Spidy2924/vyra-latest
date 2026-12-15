FROM alpine:3.20
RUN apk add --no-cache curl jq
COPY demo/init/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
ENTRYPOINT ["/entrypoint.sh"]
