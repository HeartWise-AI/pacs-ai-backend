Important: Models are stored on huggingface, please refer to [pacs-ai-examples](https://huggingface.co/heartwise/pacs-ai-examples).

To build the docker image and push it to the docker hub, run the following command:

```
docker build --secret id=hf_token,src=./hf_token.txt -t heartwisehub/echo-prime_view-classifier:1.0 .
docker push heartwisehub/echo-prime_view-classifier:1.0
```

To run the docker image locally for testing, run the following command:
```
docker run -p 8000:8000 heartwisehub/echo-prime_view-classifier:1.0
```

If you want to add GPU support, run the following command:
```
docker run -p 8000:8000 --gpus all heartwisehub/echo-prime_view-classifier:1.0
```

To run the docker image locally for debugging with the pacs network, run the following command and then you can attach to the container and debug it:
```
docker run -it --network pacs-net --gpus all --entrypoint /bin/bash heartwisehub/echo-prime_view-classifier:1.0
```

## Changelog

- Unreleased (after 1.0.2): nginx waits 300 seconds for a prediction, as long as api-pacs does, instead of the default 60.
