# Keep direct access as an Android MVP release gate

The public Android MVP must support direct KNMI access with a user-supplied key and no RainVector service dependency. Confirm the provider accepts this access pattern and validate decoding on a Google-free Android device before calling the release the MVP; a clearly labeled cache-only preview may ship earlier. Prefer pure Go for the decoder, but allow a freely licensed, source-buildable native fallback isolated in the provider adapter rather than dropping direct access or introducing a server dependency into the calculation core.
