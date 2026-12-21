CUDA_INC ?= /usr/local/cuda/include
MIB ?= 512
WORKERS ?= 1
.PHONY: all test bench
all:
	go build -o grm .
test:
	go vet ./...
	go test -race ./...
checkpoint/bench checkpoint/replica: %: %.c checkpoint/trial.h
	$(CC) -std=c11 -D_POSIX_C_SOURCE=200809L -O2 -Wall -Wextra -Werror -I$(CUDA_INC) $< -lcuda -o $@
bench: checkpoint/bench
	timeout 120 ./checkpoint/bench $(MIB) $(WORKERS)
