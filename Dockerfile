# Stage 1: Build
FROM golang:1.21-alpine AS builder

# Чтобы собрать под конкретную архитектуру вручную, можно раскомментировать ARG:
# ARG GOARCH=amd64 
# ARG GOARCH=arm64

WORKDIR /app
COPY . .

# Инициализируем модули и скачиваем зависимости
RUN go mod init mqtt-bridge && go mod tidy

# Собираем статический бинарник. 
# CGO_ENABLED=0 делает его независимым от библиотек системы (static link)
# Если вы используете ARG GOARCH выше, добавьте переменную в команду сборки:
# RUN CGO_ENABLED=0 GOOS=linux GOARCH=${GOARCH} go build -o bridge .
RUN CGO_ENABLED=0 GOOS=linux go build -o bridge .

# Stage 2: Run
FROM alpine:latest
RUN apk --no-cache add ca-certificates

# Установка часового пояса (часто нужно для логов в автоматизации)
RUN apk add --no-cache tzdata
ENV TZ=Europe/Moscow

WORKDIR /root/
COPY --from=builder /app/bridge .

# Даем права на выполнение
RUN chmod +x ./bridge

CMD ["./bridge"]
