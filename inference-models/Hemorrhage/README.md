To build the docker image and push it to the docker hub, run the following command:

```sh
docker build -t heartwisehub/hemorrhage:1.0.0 .
docker push heartwisehub/hemorrhage:1.0.0
```

To run the docker image locally for testing, run the following command:

```sh
docker run -p 8000:8000 --gpus all --shm-size 2g heartwisehub/hemorrhage:1.0.0
```

To run the docker image locally for debugging with the pacs network, run the following command and then you can attach to the container and debug it:

```sh
docker run -it --network pacs-net --gpus all --shm-size 2g --entrypoint /bin/bash heartwisehub/hemorrhage:1.0.0
```

## Changelog

- Unreleased (after 1.0.4): nginx waits 300 seconds for a prediction, as long as api-pacs does, instead of the default 60.
