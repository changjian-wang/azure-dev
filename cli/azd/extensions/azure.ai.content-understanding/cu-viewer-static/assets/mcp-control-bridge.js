(() => {
  const nativeFetch = window.fetch.bind(window);
  const clientId = crypto.randomUUID();
  let pendingSequence = 0;
  const delay = (milliseconds, signal) =>
    new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        signal?.removeEventListener("abort", abort);
        resolve();
      }, milliseconds);
      const abort = () => {
        clearTimeout(timer);
        reject(signal.reason);
      };
      if (signal?.aborted) {
        abort();
      } else {
        signal?.addEventListener("abort", abort, { once: true });
      }
    });

  async function acknowledge(url, sequence) {
    const acknowledgementURL = new URL(url);
    acknowledgementURL.pathname += "/ack";
    let wait = 250;
    for (;;) {
      try {
        const response = await nativeFetch(acknowledgementURL, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ sequence }),
        });
        if (response.status === 204) {
          return;
        }
        if (response.status < 500) {
          console.error(`Viewer command acknowledgement failed (${response.status}).`);
          return;
        }
      } catch {
        await delay(wait);
        wait = Math.min(wait * 2, 5000);
        continue;
      }
      await delay(wait);
      wait = Math.min(wait * 2, 5000);
    }
  }

  window.fetch = async (input, init) => {
    const requestURL = new URL(input instanceof Request ? input.url : input, location.href);
    if (!requestURL.pathname.endsWith("/mcp-control")) {
      return nativeFetch(input, init);
    }

    const request = new Request(input, init);
    if (request.method !== "GET") {
      return nativeFetch(request);
    }
    const url = new URL(request.url);

    url.searchParams.set("client_id", clientId);
    let wait = 250;
    for (;;) {
      if (request.signal.aborted) {
        throw request.signal.reason;
      }
      url.searchParams.set("after", String(pendingSequence));
      try {
        const response = await nativeFetch(new Request(url, request));
        if (response.status >= 500) {
          await delay(wait, request.signal);
          wait = Math.min(wait * 2, 5000);
          continue;
        }
        if (response.ok && response.status !== 204) {
          const json = response.json.bind(response);
          response.json = async () => {
            const command = await json();
            if (
              Number.isSafeInteger(command?.sequence) &&
              command.sequence > pendingSequence &&
              (command.kind === "field" || command.kind === "markdown") &&
              typeof command.target === "string" &&
              command.target
            ) {
              pendingSequence = command.sequence;
              requestAnimationFrame(() =>
                requestAnimationFrame(() => void acknowledge(url, command.sequence)),
              );
            }
            return command;
          };
        }
        return response;
      } catch (error) {
        if (request.signal.aborted) {
          throw error;
        }
        await delay(wait, request.signal);
        wait = Math.min(wait * 2, 5000);
      }
    }
  };
})();
