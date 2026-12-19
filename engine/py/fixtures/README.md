# Inference fixture

`ppe_public_domain.jpg` is the image the CI job `inference` feeds to the real
PPE checkpoint. It exists so that "the model runs" can be checked against a
detection that is known to be there, instead of against a photo the model has
nothing to say about.

Source: "US Navy 081204-N-4307V-059 Seabees place concrete through an access
hole.jpg", U.S. Navy photo by Lt. Steven Voris, Chinhae, South Korea,
4 December 2008.
<https://commons.wikimedia.org/wiki/File:US_Navy_081204-N-4307V-059_Seabees_place_concrete_through_an_access_hole.jpg>

Licence: public domain (work of the U.S. federal government). Resized from the
1500x2100 original to 900x1260, JPEG quality 80.

What the shipped checkpoint (`hf://Hexmon/vyra-yolo-ppe-detection/best.pt`) does
with it, measured on CPU with the worker's own defaults (`PPE_CONF=0.35`,
`PPE_IMG_SIZE=640`, `PPE_REQUIRE_PERSON_ASSOCIATION=true`):

    NO-Safety Vest  0.49

That is the expected result: the workers in the photo are wearing hard hats and
camouflage uniforms, not high-visibility vests. The CI job asserts that this
class comes back above 0.35. It is one detection on one image; it proves the
weights load and the inference path works, not that the model is accurate. The
model's accuracy is a separate question and is not covered by this job.

A note on the demo image: `engine/no_hardhat.jpeg`, the photo the demo and the
RTSP example use, produces no detections at all from this checkpoint (zero boxes
down to confidence 0.01). It is a street scene with two riders at a distance,
which is outside what the model was trained on. That is why this fixture exists
and why the smoke script reports the demo image separately without asserting on
it.
