FROM public.ecr.aws/docker/library/python:3.12-slim
RUN pip install --no-cache-dir ddtrace==4.17.2
COPY app.py /app.py
CMD ["python", "/app.py"]
