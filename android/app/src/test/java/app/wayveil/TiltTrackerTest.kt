package app.wayveil

import org.junit.Assert.*
import org.junit.Test

class TiltTrackerTest {
    private fun TiltTracker.turn(rateX: Float, rateY: Float, seconds: Float, quarterTurns: Int = 0) =
        repeat((seconds * 100).toInt()) { update(rateX, rateY, .01f, quarterTurns) }

    @Test fun staysNeutralWithoutRotation() {
        val tracker = TiltTracker()
        tracker.turn(0f, 0f, 1f)
        assertEquals(0f, tracker.x, 0f)
        assertEquals(0f, tracker.y, 0f)
    }

    @Test fun turningTheRightEdgeAwayTiltsRight() {
        val tracker = TiltTracker()
        tracker.turn(0f, .3f, .5f)
        assertTrue(tracker.x > .2f)
        assertEquals(0f, tracker.y, 1e-6f)
    }

    @Test fun turningTheTopEdgeAwayTiltsUp() {
        val tracker = TiltTracker()
        tracker.turn(-.3f, 0f, .5f)
        assertTrue(tracker.y > .2f)
        assertEquals(0f, tracker.x, 1e-6f)
    }

    @Test fun answersASmallTurnGently() {
        // Two degrees.
        val tracker = TiltTracker()
        tracker.turn(0f, .35f, .1f)
        assertTrue(tracker.x > .05f)
        assertTrue(tracker.x < .1f)
    }

    @Test fun reachesMostOfTheRangeAtThirtyDegrees() {
        val tracker = TiltTracker()
        tracker.turn(0f, 1.5f, .35f)
        assertTrue(tracker.x > .7f)
        assertTrue(tracker.x < 1f)
    }

    @Test fun recentresWhileThePhoneRests() {
        val tracker = TiltTracker()
        tracker.turn(0f, 1.5f, .35f)
        tracker.turn(0f, 0f, 10f)
        assertTrue(tracker.x < .03f)
    }

    @Test fun comesHomeAfterATurnThereAndBack() {
        val tracker = TiltTracker()
        tracker.turn(0f, 1.5f, .2f)
        tracker.turn(0f, 0f, 2f)
        var lowest = 1f
        repeat(20) {
            tracker.update(0f, -1.5f, .01f, 0)
            lowest = minOf(lowest, tracker.x)
        }
        assertTrue(lowest > -.06f)
    }

    @Test fun turningPastTheOldPoseTiltsTheOtherWay() {
        val tracker = TiltTracker()
        tracker.turn(0f, 1.5f, .2f)
        tracker.turn(0f, 0f, 2f)
        tracker.turn(0f, -1.5f, .4f)
        assertTrue(tracker.x < -.4f)
    }

    @Test fun takesAPoseHeldLongAsTheNewOne() {
        val tracker = TiltTracker()
        tracker.turn(0f, 1.5f, .2f)
        tracker.turn(0f, 0f, 30f)
        tracker.turn(0f, -1.5f, .2f)
        assertTrue(tracker.x < -.4f)
    }

    @Test fun mapsDeviceAxesToTheRotatedScreen() {
        // Turned counter-clockwise, the device's right edge becomes the top of the screen.
        val tracker = TiltTracker()
        tracker.turn(0f, .3f, .5f, quarterTurns = 1)
        assertTrue(tracker.y > .2f)
        assertEquals(0f, tracker.x, 1e-6f)
    }

    @Test fun ignoresGapsInTheSensorStream() {
        val tracker = TiltTracker()
        tracker.update(0f, 3f, 1f, 0)
        assertEquals(0f, tracker.x, 0f)
    }
}

class TiltSpringTest {
    @Test fun easesTowardsTheSensorWithoutOvershoot() {
        val spring = TiltSpring()
        spring.step(1f, 0f, 1 / 60f)
        assertTrue(spring.x > 0f)
        assertTrue(spring.x < .1f)
        var highest = 0f
        repeat(60) {
            spring.step(1f, 0f, 1 / 60f)
            highest = maxOf(highest, spring.x)
        }
        assertTrue(highest <= 1f)
        assertEquals(1f, spring.x, 1e-3f)
        assertEquals(0f, spring.y, 0f)
    }

    @Test fun smoothsTheBeatOfTheSensorRate() {
        // A 100 Hz sensor read at 60 fps hands a steady turn over in steps of two samples, two samples and one.
        val spring = TiltSpring()
        var target = 0f
        val steps = mutableListOf<Float>()
        repeat(90) { frame ->
            target += if (frame % 3 == 2) .01f else .02f
            val before = spring.x
            spring.step(target, 0f, 1 / 60f)
            if (frame >= 60) steps += spring.x - before
        }
        assertTrue(steps.max() - steps.min() < .002f)
    }

    @Test fun resetReturnsToNeutral() {
        val spring = TiltSpring()
        repeat(10) { spring.step(.5f, .5f, 1 / 60f) }
        spring.reset()
        assertEquals(0f, spring.x, 0f)
        assertEquals(0f, spring.y, 0f)
    }
}
