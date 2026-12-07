#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <unistd.h>

int main(int argc, char **argv) {
    if (argc == 2 && !strcmp(argv[1], "-v")) {
        puts("smartdns 1.2026.08.05-0921");
        return 0;
    }
    if (argc != 5 || strcmp(argv[1], "-c") || strcmp(argv[3], "-p"))
        return 1;
    FILE *conf = fopen(argv[2], "r");
    if (!conf)
        return 1;
    int dies = 0;
    char line[256];
    while (fgets(line, sizeof(line), conf)) {
        if (!strcmp(line, "nostart\n"))
            return 1;
        if (!strcmp(line, "dies\n"))
            dies = 1;
    }
    fclose(conf);
    // Hold a separate lock across PID file removal, like an open DNS socket.
    char listener[1024];
    snprintf(listener, sizeof(listener), "%s/listener", getenv("SMARTDNS_RUN"));
    int socket = open(listener, O_CREAT | O_WRONLY, 0600);
    if (socket < 0 || flock(socket, LOCK_EX | LOCK_NB)) {
        fputs("listener already in use\n", stderr);
        return 255;
    }
    pid_t pid = fork();
    if (pid != 0)
        return pid < 0 ? 1 : 0;
    FILE *pidfile = fopen(argv[4], "w");
    if (!pidfile)
        return 1;
    fprintf(pidfile, "%ld\n", (long)getpid());
    fclose(pidfile);
    if (dies) {
        usleep(300000);
        unlink(argv[4]);
        return 1;
    }
    for (;;)
        pause();
}
